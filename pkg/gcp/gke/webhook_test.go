package gke

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	auth "k8s.io/api/authentication/v1"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

func TestWebhookTokens(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	tokens := iamcheck.NewTokens(func() time.Time { return now }, bytes.NewReader(make([]byte, 24)))
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: tokens})
	defer guard.Close()
	db, err := gcplocal.OpenProjectDB(dir, "my-project")
	must(t, err)
	defer db.Close()
	must(t, iampolicy.Migrate(db))
	const member = "sa@my-project.iam.gserviceaccount.com"
	_, err = iampolicy.Set(db, "projects/my-project", &iampb.Policy{Bindings: []*iampb.Binding{{
		Role: "roles/container.clusterViewer", Members: []string{"user:dev@example.test", "serviceAccount:" + member},
	}}}, nil, nil)
	must(t, err)
	issued, _, err := tokens.Issue(member, time.Hour)
	must(t, err)
	enforced := TokenAuthorizer{Tokens: tokens, Guard: guard}
	for _, test := range []struct {
		name                     string
		auth                     TokenAuthorizer
		project, token, username string
	}{
		{"anonymous", TokenAuthorizer{}, "my-project", "", ""},
		{"google token when disabled", TokenAuthorizer{}, "my-project", "opaque", "gcp-local"},
		{"admin", enforced, "my-project", iamcheck.AdminToken, "gcp-local"},
		{"bound user", enforced, "my-project", "gcp-local:user:dev@example.test", "user:dev@example.test"},
		{"other project", enforced, "other-project", "gcp-local:user:dev@example.test", ""},
		{"unbound user", enforced, "my-project", "gcp-local:user:other@example.test", ""},
		{"unknown token", enforced, "my-project", "opaque", ""},
		{"issued token", enforced, "my-project", issued, "serviceAccount:" + member},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := auth.TokenReview{Spec: auth.TokenReviewSpec{Token: test.token, Audiences: []string{"kubernetes"}}}
			raw, err := json.Marshal(&req)
			must(t, err)
			w := httptest.NewRecorder()
			test.auth.handler(test.project)(w, httptest.NewRequest("POST", "/", bytes.NewReader(raw)))
			if w.Code != 200 {
				t.Fatalf("webhook: %d %s", w.Code, w.Body)
			}
			var response auth.TokenReview
			must(t, json.Unmarshal(w.Body.Bytes(), &response))
			got := response.Status
			if got.Authenticated != (test.username != "") || got.User.Username != test.username {
				t.Fatalf("token decision: %+v", got)
			}
			if got.Authenticated && (len(got.User.Groups) != 1 || got.User.Groups[0] != "system:masters" || len(got.Audiences) != 1) {
				t.Fatalf("authenticated user: %+v", got)
			}
		})
	}
	now = now.Add(time.Hour)
	if user := enforced.username("my-project", issued); user != "" {
		t.Fatalf("expired token accepted as %s", user)
	}
}

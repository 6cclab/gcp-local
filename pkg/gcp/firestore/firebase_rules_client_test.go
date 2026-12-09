package firestore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"google.golang.org/api/firebaserules/v1"
	"google.golang.org/api/option"
)

func TestFirebaseStorageRulesClient(t *testing.T) {
	s, err := Open(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewServer(s.RulesHandler())
	defer srv.Close()
	api, err := firebaserules.NewService(context.Background(), option.WithEndpoint(srv.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	const parent = "projects/my-project"
	source := &firebaserules.Source{Files: []*firebaserules.File{
		{Name: "storage.rules", Content: `service firebase.storage { match /b/{bucket}/o { match /{all=**} { allow read: if false; } } }`},
	}}
	if _, err := api.Projects.Test(parent, &firebaserules.TestRulesetRequest{Source: source}).Do(); err != nil {
		t.Fatal(err)
	}
	rules, err := api.Projects.Rulesets.Create(parent, &firebaserules.Ruleset{Source: source}).Do()
	if err != nil {
		t.Fatal(err)
	}
	const name = parent + "/releases/firebase.storage/my-bucket"
	if _, err := api.Projects.Releases.Create(parent, &firebaserules.Release{Name: name, RulesetName: rules.Name}).Do(); err != nil {
		t.Fatal(err)
	}
	release, err := api.Projects.Releases.Get(name).Do()
	if err != nil || release.RulesetName != rules.Name {
		t.Fatalf("release: %v %v", release, err)
	}
	got, err := api.Projects.Rulesets.Get(rules.Name).Do()
	if err != nil || got.Source.Files[0].Content != source.Files[0].Content {
		t.Fatalf("ruleset: %v %v", got, err)
	}
	if _, err := api.Projects.Releases.Delete(name).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Projects.Rulesets.Delete(rules.Name).Do(); err != nil {
		t.Fatal(err)
	}
}

func TestFirebaseRulesIAM(t *testing.T) {
	dir := t.TempDir()
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: iamcheck.NewTokens(nil, nil)})
	defer guard.Close()
	s, err := Open(dir, Options{RulesGuard: guard})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := s.RulesHandler()
	for _, prefix := range []string{"", "/firebaserules"} {
		for _, token := range []string{"", iamcheck.OwnerToken} {
			req := httptest.NewRequest(http.MethodGet, prefix+"/v1/projects/my-project/rulesets", nil)
			want := http.StatusUnauthorized
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
				want = http.StatusOK
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != want {
				t.Errorf("%s rulesets: %d %s", prefix, w.Code, w.Body.String())
			}
		}
	}
}

package firestore

import (
	"encoding/base64"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func TestRequestAuthContext(t *testing.T) {
	now := time.Unix(100, 0)
	tokens := iamcheck.NewTokens(func() time.Time { return now }, nil)
	const email = "worker@my-project.iam.gserviceaccount.com"
	sa, _, err := tokens.Issue(email, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	jwt := func(issuer, aud string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"`+issuer+`","aud":"`+aud+`","sub":"test-user","exp":300}`)) + "."
	}
	for _, tt := range []struct {
		token string
		want  eventIdentity
	}{
		{sa, eventIdentity{"service_account", email}},
		{jwt("https://securetoken.google.com/my-project", "my-project"), eventIdentity{"user", "test-user"}},
		{jwt("https://securetoken.google.com/other-project", "other-project"), eventIdentity{"unknown", ""}},
		{"placeholder", eventIdentity{"unknown", ""}},
		{"", eventIdentity{"unknown", ""}},
	} {
		req := httptest.NewRequest("POST", "/v1/projects/my-project/databases/(default)/documents:commit", nil)
		if tt.token != "" {
			req.Header.Set("Authorization", "Bearer "+tt.token)
		}
		if got := credentials(req, tokens, "projects/my-project/databases/(default)", now); got != tt.want {
			t.Errorf("credentials: got %+v, want %+v", got, tt.want)
		}
	}
}

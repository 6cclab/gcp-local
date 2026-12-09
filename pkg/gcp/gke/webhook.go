package gke

import (
	"encoding/json"
	"io"
	"net/http"

	auth "k8s.io/api/authentication/v1"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

// TokenAuthorizer authenticates tokens from the Kubernetes API servers.
type TokenAuthorizer struct {
	Tokens *iamcheck.Tokens
	Guard  *iamcheck.Guard
}

func (a TokenAuthorizer) username(project, token string) string {
	if token == "" {
		return ""
	}
	if a.Guard == nil {
		return "gcp-local"
	}
	principal, err := a.Tokens.Resolve(token)
	if err != nil || a.Guard.Check(principal, "container.clusters.get", "projects/"+project, nil) != nil {
		return ""
	}
	if principal.Admin {
		return "gcp-local"
	}
	return principal.Member
}

func (a TokenAuthorizer) handler(project string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var review auth.TokenReview
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&review); err != nil {
			http.Error(w, "Invalid TokenReview", http.StatusBadRequest)
			return
		}
		username := a.username(project, review.Spec.Token)
		out := auth.TokenReview{TypeMeta: review.TypeMeta}
		if username != "" {
			out.Status = auth.TokenReviewStatus{Authenticated: true, User: auth.UserInfo{Username: username, Groups: []string{"system:masters"}}, Audiences: review.Spec.Audiences}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	}
}

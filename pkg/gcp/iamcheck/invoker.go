package iamcheck

import (
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/oidc"
)

// IDTokenVerifier verifies a signed ID token for its intended audience.
type IDTokenVerifier interface {
	VerifyOIDC(token, audience string) (*oidc.Claims, error)
}

// AllowsInvoker applies the resource's invoker policy to an HTTP request.
func AllowsInvoker(r *http.Request, guard *Guard, verifier IDTokenVerifier, permission, resource, collection string, audiences ...string) bool {
	collections := []string{collection}
	if guard == nil || guard.Check(Principal{}, permission, resource, collections) == nil {
		return true
	}
	if verifier == nil {
		return false
	}
	token := BearerToken(r)
	if forwarded := r.Header.Get("X-Serverless-Authorization"); forwarded != "" {
		token = strings.TrimSpace(strings.TrimPrefix(forwarded, "Bearer "))
	}
	for _, audience := range audiences {
		if audience == "" {
			continue
		}
		if claims, err := verifier.VerifyOIDC(token, audience); err == nil && claims.Email != "" {
			return guard.Check(Principal{Member: "serviceAccount:" + claims.Email}, permission, resource, collections) == nil
		}
	}
	return false
}

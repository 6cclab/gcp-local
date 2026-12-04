package gateway

import (
	"net/http"
	"strings"
)

// RefreshHandler answers OAuth's refresh-token grant (POST
// .../oauth2/v3/token), which firebase-tools sends to refresh its signed-in
// account, for instance when a command needs more scopes. The access token
// is the refresh token handed back: firebase-tools only needs one to carry
// on, and sends gcp-local the Firebase emulators' "owner" token instead.
func RefreshHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/token") {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "gcp-local only answers token refreshes here (POST .../oauth2/v3/token).")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := r.ParseMultipartForm(1 << 20); err != nil && err != http.ErrNotMultipart {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": err.Error()})
			return
		}
		token := r.FormValue("refresh_token")
		if r.FormValue("grant_type") != "refresh_token" || token == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type",
				"error_description": "gcp-local only refreshes tokens here: send grant_type=refresh_token with a refresh_token."})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": token, "expires_in": 3600, "token_type": "Bearer", "scope": r.FormValue("scope")})
	})
}

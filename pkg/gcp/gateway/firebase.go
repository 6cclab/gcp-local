package gateway

import (
	"fmt"
	"net/http"
	"strings"

	"gcp-local/pkg/gcp/gcplocal"
)

// FirebaseHandler answers the Firebase Management API calls firebase-tools
// makes to deploy functions: a project's Firebase details and the
// adminSdkConfig it passes to functions as FIREBASE_CONFIG. Every gcp-local
// project counts as a Firebase project. Its default bucket is
// PROJECT.firebasestorage.app, as for projects created since late 2024, and
// it has no Realtime Database, so databaseURL is left out.
func (g *Gateway) FirebaseHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method != http.MethodGet || len(parts) < 3 || !versionSegment.MatchString(parts[0]) || parts[1] != "projects" {
			writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED",
				fmt.Sprintf("gcp-local doesn't emulate this Firebase Management API call: %s %s.", r.Method, r.URL.Path))
			return
		}
		id, ok := gcplocal.ResolveProject(g.stateDir, parts[2])
		if !ok {
			writeError(w, http.StatusForbidden, "PERMISSION_DENIED",
				fmt.Sprintf("Project %q not found or permission denied.", parts[2]))
			return
		}
		bucket := id + ".firebasestorage.app"
		switch {
		case len(parts) == 3:
			writeJSON(w, http.StatusOK, map[string]any{
				"name": "projects/" + id, "projectId": id, "projectNumber": gcplocal.ProjectNumber(id),
				"displayName": id, "state": "ACTIVE", "resources": map[string]any{"storageBucket": bucket},
			})
		case len(parts) == 4 && parts[3] == "adminSdkConfig":
			writeJSON(w, http.StatusOK, map[string]any{"projectId": id, "storageBucket": bucket})
		default:
			writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED",
				fmt.Sprintf("gcp-local doesn't emulate this Firebase Management API call: %s %s.", r.Method, r.URL.Path))
		}
	})
}

// FirebaseExtensionsHandler answers the Firebase Extensions API's list of a
// project's installed extensions, which firebase-tools reads on every
// functions deploy: gcp-local has none. Installing one isn't emulated.
func (g *Gateway) FirebaseExtensionsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method != http.MethodGet || len(parts) != 4 || !versionSegment.MatchString(parts[0]) || parts[1] != "projects" || parts[3] != "instances" {
			writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED",
				fmt.Sprintf("gcp-local doesn't emulate Firebase Extensions: %s %s.", r.Method, r.URL.Path))
			return
		}
		if _, ok := gcplocal.ResolveProject(g.stateDir, parts[2]); !ok {
			writeError(w, http.StatusForbidden, "PERMISSION_DENIED",
				fmt.Sprintf("Project %q not found or permission denied.", parts[2]))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	})
}

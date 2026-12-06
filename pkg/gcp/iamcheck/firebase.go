package iamcheck

import (
	"encoding/json"
	"net/http"
	"strings"
)

// AllowFirebaseHTTP applies project IAM to Firebase's JSON-only APIs.
func AllowFirebaseHTTP(g *Guard, w http.ResponseWriter, r *http.Request, project, permission string) bool {
	if g == nil {
		return true
	}
	if err := g.CheckHTTP(r, permission, "projects/"+project, nil); err != nil {
		code, state := err.HTTPStatus()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "status": state, "message": err.Error()}})
		return false
	}
	return true
}

// FirebaseRules guards ruleset and release operations exposed by Firestore.
func FirebaseRules(g *Guard, next http.Handler) http.Handler {
	if g == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/firebaserules/")
		p := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 5)
		if len(p) < 3 || p[0] != "v1" || p[1] != "projects" {
			next.ServeHTTP(w, r)
			return
		}
		project, test := strings.CutSuffix(p[2], ":test")
		permission := "firebaserules.rulesets.test"
		if !test && len(p) >= 4 {
			verb := ""
			switch r.Method {
			case http.MethodGet:
				verb = "list"
				if len(p) == 5 {
					verb = "get"
				}
			case http.MethodPost:
				verb = "create"
			case http.MethodPatch:
				verb = "update"
			case http.MethodDelete:
				verb = "delete"
			}
			permission = "firebaserules." + p[3] + "." + verb
		}
		if AllowFirebaseHTTP(g, w, r, project, permission) {
			next.ServeHTTP(w, r)
		}
	})
}

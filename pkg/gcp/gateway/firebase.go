package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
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
		if len(parts) >= 4 && versionSegment.MatchString(parts[0]) && parts[1] == "projects" && parts[3] == "webApps" {
			g.webApps(w, r, parts[2], parts[4:])
			return
		}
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
		if !g.firebaseAllowed(w, r, id, "firebase.projects.get") {
			return
		}
		bucket := id + ".firebasestorage.app"
		switch {
		case len(parts) == 3:
			writeJSON(w, http.StatusOK, map[string]any{
				"name": "projects/" + id, "projectId": id, "projectNumber": gcplocal.ProjectNumber(id),
				"displayName": id, "state": "ACTIVE", "resources": map[string]any{"storageBucket": bucket, "hostingSite": id, "realtimeDatabaseInstance": id},
			})
		case len(parts) == 4 && parts[3] == "adminSdkConfig":
			writeJSON(w, http.StatusOK, map[string]any{"projectId": id, "storageBucket": bucket})
		default:
			writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED",
				fmt.Sprintf("gcp-local doesn't emulate this Firebase Management API call: %s %s.", r.Method, r.URL.Path))
		}
	})
}

// FirebaseExtensionsHandler stores deployment metadata for extension instances.
func (g *Gateway) FirebaseExtensionsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(p) < 4 || len(p) > 5 || p[0] != "v1beta" || p[1] != "projects" {
			http.NotFound(w, r)
			return
		}
		project, ok := g.firebaseProject(w, p[2])
		if !ok {
			return
		}
		if p[3] == "operations" && len(p) == 5 && r.Method == http.MethodGet {
			if !g.firebaseAllowed(w, r, project, "firebaseextensions.operations.get") {
				return
			}
			db, err := g.firebaseDB(project)
			if err != nil {
				firebaseResult(w, nil, err)
				return
			}
			out, err := firebaseGet(db, "extensions/operations/"+p[4])
			firebaseResult(w, out, err)
			return
		}
		if p[3] != "instances" {
			http.NotFound(w, r)
			return
		}
		if !g.firebaseAllowed(w, r, project, "firebaseextensions.instances."+firebaseVerb(r, len(p) == 4)) {
			return
		}
		db, err := g.firebaseDB(project)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		const prefix = "extensions/instances/"
		switch {
		case r.Method == http.MethodGet && len(p) == 4:
			items, err := firebaseList(db, prefix, true)
			out := map[string]any{}
			if len(items) > 0 {
				out["instances"] = items
			}
			firebaseResult(w, out, err)
		case r.Method == http.MethodGet && len(p) == 5:
			out, err := firebaseGet(db, prefix+p[4])
			firebaseResult(w, out, err)
		case r.Method == http.MethodPost && len(p) == 4:
			instance := map[string]json.RawMessage{}
			if !firebaseBody(w, r, &instance) {
				return
			}
			var name string
			_ = json.Unmarshal(instance["name"], &name)
			id, valid := strings.CutPrefix(name, "projects/"+p[2]+"/instances/")
			if !valid || id == "" || strings.Contains(id, "/") || instance["config"] == nil {
				writeError(w, 400, "INVALID_ARGUMENT", "An extension instance needs a name and config.")
				return
			}
			instance["state"] = json.RawMessage(`"ACTIVE"`)
			var config map[string]json.RawMessage
			if json.Unmarshal(instance["config"], &config) != nil || config == nil {
				writeError(w, 400, "INVALID_ARGUMENT", "Invalid extension instance config.")
				return
			}
			if len(config["source"]) == 0 || string(config["source"]) == "null" {
				spec := map[string]json.RawMessage{}
				spec["version"] = config["extensionVersion"]
				config["source"], _ = json.Marshal(map[string]any{"spec": spec})
				instance["config"], _ = json.Marshal(config)
			}
			now, _ := json.Marshal(g.now().UTC())
			instance["createTime"], instance["updateTime"] = now, now
			if r.URL.Query().Get("validateOnly") == "true" {
				firebaseResult(w, instance, nil)
				return
			}
			body, _ := json.Marshal(instance)
			op := map[string]any{"name": "projects/" + project + "/operations/install-" + id, "done": true, "response": instance}
			opBody, _ := json.Marshal(op)
			tx, err := db.Begin()
			if err != nil {
				firebaseResult(w, nil, err)
				return
			}
			defer tx.Rollback()
			res, err := tx.Exec(`INSERT OR IGNORE INTO firebase_resources(name,body) VALUES (?,?)`, prefix+id, body)
			if err == nil {
				if n, _ := res.RowsAffected(); n == 0 {
					writeError(w, 409, "ALREADY_EXISTS", "Extension instance already exists.")
					return
				}
				_, err = tx.Exec(`INSERT INTO firebase_resources(name,body) VALUES (?,?)`, "extensions/operations/install-"+id, opBody)
			}
			if err == nil {
				err = tx.Commit()
			}
			firebaseResult(w, op, err)
		default:
			http.NotFound(w, r)
		}
	})
}

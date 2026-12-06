package gateway

import (
	"encoding/json"
	"net/http"
	"strings"

	"gcp-local/pkg/gcp/gcplocal"
)

func databaseInstance(project, id string) map[string]string {
	return map[string]string{
		"name":        "projects/" + project + "/locations/us-central1/instances/" + id,
		"databaseUrl": "https://" + id + ".firebaseio.com",
		"type":        "DEFAULT_DATABASE", "state": "ACTIVE",
	}
}

func (g *Gateway) FirebaseDatabaseHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(p) < 6 || len(p) > 7 || p[0] != "v1beta" || p[1] != "projects" || p[3] != "locations" || p[5] != "instances" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		project, ok := g.firebaseProject(w, p[2])
		if !ok || !g.firebaseAllowed(w, r, project, "firebasedatabase.instances."+firebaseVerb(r, len(p) == 6)) {
			return
		}
		if len(p) == 6 {
			writeJSON(w, 200, map[string]any{"instances": []any{databaseInstance(project, project)}})
			return
		}
		db, err := g.firebaseDB(project)
		if err == nil {
			err = firebaseSet(db, "database/instances/"+p[6], databaseInstance(project, p[6]))
		}
		firebaseResult(w, databaseInstance(project, p[6]), err)
	})
}

func (g *Gateway) FirebaseDatabaseRulesHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("ns")
		dryRun := r.URL.Query().Get("dryRun") == "true"
		// firebase-tools appends the settings path after the namespace query.
		settings := r.URL.Path == "/.settings/rules.json"
		if r.URL.Path == "/" {
			if namespace, query, ok := strings.Cut(id, "?"); ok {
				id = namespace
				dryRun = query == "dryRun=true"
			}
			id, settings = strings.CutSuffix(id, "/.settings/rules.json")
		}
		if !settings || id == "" || (r.Method != http.MethodGet && r.Method != http.MethodPut) {
			http.NotFound(w, r)
			return
		}
		projects, err := gcplocal.ListProjects(g.stateDir)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		for _, project := range projects {
			db, err := g.firebaseDB(project)
			if err != nil {
				firebaseResult(w, nil, err)
				return
			}
			if _, err := firebaseGet(db, "database/instances/"+id); err != nil {
				continue
			}
			if !g.firebaseAllowed(w, r, project, "firebasedatabase.instances."+firebaseVerb(r, false)) {
				return
			}
			key := "database/rules/" + id
			if r.Method == http.MethodGet {
				out, err := firebaseGet(db, key)
				firebaseResult(w, out, err)
				return
			}
			var raw json.RawMessage
			if !firebaseBody(w, r, &raw) {
				return
			}
			var text string
			if json.Unmarshal(raw, &text) == nil {
				raw = json.RawMessage(text)
			}
			var body struct{ Rules map[string]json.RawMessage }
			if json.Unmarshal(raw, &body) != nil || body.Rules == nil {
				writeError(w, 400, "INVALID_ARGUMENT", "The document must contain a rules object.")
				return
			}
			if !dryRun {
				err = firebaseSet(db, key, map[string]any{"rules": body.Rules})
			}
			firebaseResult(w, map[string]string{"status": "ok"}, err)
			return
		}
		http.NotFound(w, r)
	})
}

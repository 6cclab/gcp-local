package gateway

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func databaseInstance(project, id string) map[string]string {
	return map[string]string{
		"name":        "projects/" + project + "/locations/us-central1/instances/" + id,
		"databaseUrl": "https://" + id + ".firebaseio.com",
		"type":        "DEFAULT_DATABASE", "state": "ACTIVE",
	}
}

// DatabaseInstance is a Realtime Database instance and its deployed rules.
type DatabaseInstance struct {
	Project, Name string
	// Rules is the {"rules": {...}} document deployed to the instance, if any.
	Rules json.RawMessage
}

// SetDatabaseRules makes deployed Realtime Database rules take effect: apply
// gets an instance's rules when they're deployed (not on a dry run). An
// error from it refuses the deploy.
func (g *Gateway) SetDatabaseRules(apply func(instance string, rules json.RawMessage) error) {
	g.applyDatabaseRules = apply
}

// DatabaseInstances lists every project's Realtime Database instances: the
// default one, named for the project, and those created by name.
func (g *Gateway) DatabaseInstances() []DatabaseInstance {
	projects, _ := gcplocal.ListProjects(g.stateDir)
	var out []DatabaseInstance
	for _, project := range projects {
		db, err := g.firebaseDB(project)
		if err != nil {
			continue
		}
		names := map[string]bool{project: true}
		items, _ := firebaseList(db, "database/instances/", true)
		for _, item := range items {
			var inst map[string]string
			if json.Unmarshal(item, &inst) == nil && inst["name"] != "" {
				names[inst["name"][strings.LastIndex(inst["name"], "/")+1:]] = true
			}
		}
		for name := range names {
			rules, _ := firebaseGet(db, "database/rules/"+name)
			out = append(out, DatabaseInstance{Project: project, Name: name, Rules: rules})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project+"/"+out[i].Name < out[j].Project+"/"+out[j].Name })
	return out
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
				if g.applyDatabaseRules != nil {
					if err := g.applyDatabaseRules(id, raw); err != nil {
						writeError(w, 400, "INVALID_ARGUMENT", err.Error())
						return
					}
				}
				err = firebaseSet(db, key, map[string]any{"rules": body.Rules})
			}
			firebaseResult(w, map[string]string{"status": "ok"}, err)
			return
		}
		http.NotFound(w, r)
	})
}

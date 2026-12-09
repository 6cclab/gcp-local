// Package gcp is gcp-local's console API, under /_gcp-local/api/v1/. The app
// itself and what both consoles share is in pkg/console. Resources are read
// and changed through each service's own GCP API, which the console proxies;
// the console API adds only what those APIs don't have: the services and
// their health, the projects, the catalog of resource types, what Terraform
// manages, the metrics on the overview, and build and task logs.
package console

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/iac"
)

// Prefix is where the console is served.
const Prefix = "/_gcp-local/"

// apiPrefix is where its API is.
const apiPrefix = Prefix + "api/v1/"

//go:embed catalog.json
var catalogJSON []byte

// Console serves the UI and its API.
type Console struct {
	StateDir       string
	DefaultProject string
	// Home is gcp-local's home directory, where `stackyard gcp terraform`
	// records the configurations it runs.
	Home string
	// URLs maps each running service to its base URL (http://host:port).
	URLs map[string]string
	// Services are read for the facts their APIs don't return.
	Services *Services
	// Metrics, when set, samples containers and the state directory.
	Metrics *console.Metrics
	// UI is the built single-page app; nil serves the embedded one.
	UI fs.FS

	proxies console.Proxies
}

// Mount serves the console under Prefix and the app's files under
// console.AssetPrefix, sends "/" to the console, and passes everything else
// to next.
func (c *Console) Mount(next http.Handler) http.Handler {
	return console.Mount(Prefix, c, next, c.UI, true)
}

func (c *Console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, isAPI := strings.CutPrefix(r.URL.Path, apiPrefix)
	if !isAPI {
		console.ServeUI(w, r, c.UI, Prefix)
		return
	}
	if service, _, ok := strings.Cut(strings.TrimPrefix(rest, "proxy/"), "/"); strings.HasPrefix(rest, "proxy/") && ok {
		c.proxy(w, r, service)
		return
	}
	if r.Method != http.MethodGet {
		console.WriteError(w, http.StatusMethodNotAllowed, "The console API only reads. Change resources through proxy/SERVICE/.")
		return
	}
	parts := strings.Split(rest, "/")
	switch {
	case rest == "services":
		console.WriteJSON(w, console.Health(r.Context(), gcplocal.ServiceNames, c.URLs, gcplocal.HealthPath))
	case rest == "clouds":
		(&console.Clouds{Self: "gcp", SelfScopes: func() (any, error) { return c.projects() }}).ServeHTTP(w, r)
	case rest == "projects":
		c.serveProjects(w)
	case rest == "catalog":
		w.Header().Set("Content-Type", "application/json")
		w.Write(catalogJSON)
	case rest == "terraform":
		resources, errs := console.ReadTerraform(c.Home, iac.StateFile)
		console.WriteJSON(w, map[string]any{"resources": resources, "errors": console.ErrStrings(errs)})
	case rest == "metrics":
		if c.Metrics == nil {
			console.WriteJSON(w, console.MetricsReport{})
			return
		}
		console.WriteJSON(w, c.Metrics.Report())
	case rest == "build-log":
		c.serveText(w, c.Services.BuildLog, r.URL.Query().Get("function"), "This function has no build log.")
	case rest == "task-log":
		c.serveText(w, c.Services.TaskLog, r.URL.Query().Get("task"), "This task has no log.")
	case rest == "monitoring-outbox":
		policy := r.URL.Query().Get("policy")
		parts := strings.Split(policy, "/")
		if len(parts) != 4 || parts[0] != "projects" || parts[2] != "alertPolicies" || gcplocal.ValidateProjectID(parts[1]) != nil || c.Services == nil || c.Services.Monitoring == nil {
			console.WriteError(w, http.StatusNotFound, "Alert policy outbox unavailable.")
			return
		}
		items, err := c.Services.Monitoring.Outbox(parts[1], policy, 100)
		if err != nil {
			console.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		console.WriteJSON(w, items)
	case rest == "incidents":
		console.WriteJSON(w, c.Services.PolicyIncidents(r.URL.Query().Get("policy")))
	case len(parts) == 3 && parts[0] == "projects" && (parts[2] == "summary" || parts[2] == "locations"):
		if gcplocal.ValidateProjectID(parts[1]) != nil {
			console.WriteError(w, http.StatusNotFound, fmt.Sprintf("%q isn't a valid project ID.", parts[1]))
			return
		}
		sum := c.Services.Summary(r.Context(), parts[1])
		if parts[2] == "summary" {
			console.WriteJSON(w, sum)
		} else {
			console.WriteJSON(w, Locations(parts[1], sum))
		}
	default:
		console.WriteError(w, http.StatusNotFound, "No console API at "+r.URL.Path+".")
	}
}

func (c *Console) serveProjects(w http.ResponseWriter) {
	v, err := c.projects()
	if err != nil {
		console.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	console.WriteJSON(w, v)
}

// projects lists the projects with state, and the default one, which is
// listed even before it has any.
func (c *Console) projects() (map[string]any, error) {
	projects, err := gcplocal.ListProjects(c.StateDir)
	if err != nil {
		return nil, err
	}
	if !console.Contains(projects, c.DefaultProject) {
		projects = append(projects, c.DefaultProject)
		sort.Strings(projects)
	}
	return map[string]any{"projects": projects, "default": c.DefaultProject}, nil
}

var (
	locationRef = regexp.MustCompile(`projects/([a-z0-9-]+)/locations/([a-z0-9-]+)(/|$)`)
	regionLike  = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+(-[a-z])?$`)
)

// Locations are the locations a project's resources are in, read from its
// summary: the resource names that have one, and the fields named
// Location or Region. The console lists each of them, since not every API
// accepts "-" for all locations.
func Locations(project string, sum Summary) []string {
	data, _ := json.Marshal(sum)
	var v any
	json.Unmarshal(data, &v)
	seen := map[string]bool{}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				walk(k, e)
			}
		case []any:
			for _, e := range x {
				walk(key, e)
			}
		case string:
			for _, m := range locationRef.FindAllStringSubmatch(x, -1) {
				if m[1] == project && regionLike.MatchString(m[2]) {
					seen[m[2]] = true
				}
			}
			if l := strings.ToLower(x); (key == "Location" || key == "Region") && regionLike.MatchString(l) {
				seen[l] = true
			}
		}
	}
	walk("", v)
	out := make([]string, 0, len(seen))
	for l := range seen {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// proxy sends a request to a service's own API.
func (c *Console) proxy(w http.ResponseWriter, r *http.Request, service string) {
	base, ok := c.URLs[service]
	if !ok {
		console.WriteError(w, http.StatusNotFound, service+" isn't running.")
		return
	}
	if service == "database" {
		// The console reads and edits any data, as the emulator's owner does:
		// the database's security rules apply to its clients.
		r.Header.Set("Authorization", "Bearer owner")
	}
	c.proxies.Serve(w, r, apiPrefix+"proxy/"+service, base)
}

func (c *Console) serveText(w http.ResponseWriter, read func(string) (string, bool), name, missing string) {
	text, ok := "", false
	if c.Services != nil {
		text, ok = read(name)
	}
	if !ok {
		console.WriteError(w, http.StatusNotFound, missing)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(text))
}

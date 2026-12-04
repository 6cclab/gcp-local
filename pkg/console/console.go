// Package console serves gcp-local's management UI on the gateway port:
// a single-page app under /_gcp-local/ and the API it calls under
// /_gcp-local/api/v1/. Resources are read and changed through each
// service's own GCP API, which the console proxies; the console API adds
// only what those APIs don't have: the services and their health, the
// projects, the catalog of resource types, what Terraform manages, the
// metrics on the overview, and build and task logs.
package console

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gcp-local/pkg/gcplocal"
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
	// Home is gcp-local's home directory, where `gcp-local terraform`
	// records the configurations it runs.
	Home string
	// URLs maps each running service to its base URL (http://host:port).
	URLs map[string]string
	// Services are read for the facts their APIs don't return.
	Services *Services
	// Metrics, when set, samples containers and the state directory.
	Metrics *Metrics
	// UI is the built single-page app; nil serves the embedded one.
	UI fs.FS

	proxies sync.Map // service name -> *httputil.ReverseProxy
}

// Mount serves the console under Prefix, sends "/" to it, and passes
// everything else to next.
func (c *Console) Mount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/" && r.Method == http.MethodGet:
			http.Redirect(w, r, Prefix, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, Prefix):
			c.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (c *Console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, isAPI := strings.CutPrefix(r.URL.Path, apiPrefix)
	if !isAPI {
		c.serveUI(w, r)
		return
	}
	if service, _, ok := strings.Cut(strings.TrimPrefix(rest, "proxy/"), "/"); strings.HasPrefix(rest, "proxy/") && ok {
		c.proxy(w, r, service)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "The console API only reads. Change resources through proxy/SERVICE/.")
		return
	}
	parts := strings.Split(rest, "/")
	switch {
	case rest == "services":
		writeJSON(w, c.health(r.Context()))
	case rest == "projects":
		c.serveProjects(w)
	case rest == "catalog":
		w.Header().Set("Content-Type", "application/json")
		w.Write(catalogJSON)
	case rest == "terraform":
		resources, errs := ReadTerraform(c.Home)
		writeJSON(w, map[string]any{"resources": resources, "errors": errStrings(errs)})
	case rest == "metrics":
		if c.Metrics == nil {
			writeJSON(w, MetricsReport{})
			return
		}
		writeJSON(w, c.Metrics.Report())
	case rest == "build-log":
		c.serveText(w, c.Services.BuildLog, r.URL.Query().Get("function"), "This function has no build log.")
	case rest == "task-log":
		c.serveText(w, c.Services.TaskLog, r.URL.Query().Get("task"), "This task has no log.")
	case rest == "incidents":
		writeJSON(w, c.Services.PolicyIncidents(r.URL.Query().Get("policy")))
	case len(parts) == 3 && parts[0] == "projects" && (parts[2] == "summary" || parts[2] == "locations"):
		if gcplocal.ValidateProjectID(parts[1]) != nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("%q isn't a valid project ID.", parts[1]))
			return
		}
		sum := c.Services.Summary(r.Context(), parts[1])
		if parts[2] == "summary" {
			writeJSON(w, sum)
		} else {
			writeJSON(w, Locations(parts[1], sum))
		}
	default:
		writeError(w, http.StatusNotFound, "No console API at "+r.URL.Path+".")
	}
}

// ServiceHealth is one running service as the overview shows it.
type ServiceHealth struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Status string `json:"status"` // ok or not responding
	PID    int    `json:"pid,omitempty"`
}

var healthClient = &http.Client{Timeout: 2 * time.Second}

// health probes every service's health endpoint at once.
func (c *Console) health(ctx context.Context) []ServiceHealth {
	out := make([]ServiceHealth, 0, len(c.URLs))
	for _, name := range gcplocal.ServiceNames {
		if u, ok := c.URLs[name]; ok {
			out = append(out, ServiceHealth{Name: name, URL: u, Status: "not responding"})
		}
	}
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, out[i].URL+gcplocal.HealthPath, nil)
			if err != nil {
				return
			}
			res, err := healthClient.Do(req)
			if err != nil {
				return
			}
			defer res.Body.Close()
			var h gcplocal.Health
			if res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&h) == nil {
				out[i].Status, out[i].PID = "ok", h.PID
			}
		}()
	}
	wg.Wait()
	return out
}

func (c *Console) serveProjects(w http.ResponseWriter) {
	projects, err := gcplocal.ListProjects(c.StateDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !contains(projects, c.DefaultProject) {
		projects = append(projects, c.DefaultProject)
		sort.Strings(projects)
	}
	writeJSON(w, map[string]any{"projects": projects, "default": c.DefaultProject})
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

// proxy sends a request to a service's own API, so the console changes
// resources exactly as Terraform and the client libraries do.
func (c *Console) proxy(w http.ResponseWriter, r *http.Request, service string) {
	base, ok := c.URLs[service]
	if !ok {
		writeError(w, http.StatusNotFound, service+" isn't running.")
		return
	}
	rp, ok := c.proxies.Load(service)
	if !ok {
		target, err := url.Parse(base)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		prefix := apiPrefix + "proxy/" + service
		rp, _ = c.proxies.LoadOrStore(service, &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
			escaped := strings.TrimPrefix(pr.In.URL.EscapedPath(), prefix)
			unescaped, err := url.PathUnescape(escaped)
			if err != nil {
				unescaped = escaped
			}
			pr.SetURL(target)
			pr.Out.URL.Path, pr.Out.URL.RawPath = unescaped, escaped
			pr.Out.Host = target.Host
		}})
	}
	rp.(*httputil.ReverseProxy).ServeHTTP(w, r)
}

func (c *Console) serveText(w http.ResponseWriter, read func(string) (string, bool), name, missing string) {
	text, ok := "", false
	if c.Services != nil {
		text, ok = read(name)
	}
	if !ok {
		writeError(w, http.StatusNotFound, missing)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(text))
}

// serveUI serves the app's files, and its page for every other path, where
// the app routes on its own.
func (c *Console) serveUI(w http.ResponseWriter, r *http.Request) {
	ui := c.UI
	if ui == nil {
		ui = embeddedUI()
	}
	name := strings.TrimPrefix(path.Clean(strings.TrimPrefix(r.URL.Path, Prefix)), "/")
	if name == "." || name == "" {
		name = "index.html"
	}
	if st, err := fs.Stat(ui, name); err != nil || st.IsDir() {
		name = "index.html"
	}
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // names carry a content hash
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFileFS(w, r, ui, name)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// writeError answers in the error shape Google's APIs use, so the app reads
// every error the same way.
func writeError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func errStrings(errs []error) []string {
	out := []string{}
	for _, err := range errs {
		out = append(out, err.Error())
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

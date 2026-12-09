// Package console is what gcp-local's and aws-local's consoles share: one
// single-page app (built from web/ into dist, embedded here) served under
// /_console/, the health probe and metrics behind the overview, the
// Terraform directories the consoles read state from, the proxy to a
// service's own API, and the cloud picker's API. Each binary adds its own
// API: pkg/gcp/console and pkg/aws/console.
package console

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// AssetPrefix is where both binaries serve the app's built files, so the
// page is the same whichever console it's opened from. The page's own
// routes are under each console's prefix (/_gcp-local/, /_aws-local/).
const AssetPrefix = awslocal.AssetPrefix

// UI is the built app.
func UI() fs.FS { return embeddedUI() }

// Mount serves the console under prefix (app), the built files under
// AssetPrefix, and everything else with next. When root is set, GET / goes
// to the console: gcp-local's gateway has nothing else there, but aws-local's
// edge serves S3's bucket list at /.
func Mount(prefix string, app, next http.Handler, ui fs.FS, root bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case root && r.URL.Path == "/" && r.Method == http.MethodGet:
			http.Redirect(w, r, prefix, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, prefix):
			app.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, AssetPrefix):
			ServeUI(w, r, ui, AssetPrefix)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// ServeUI serves the app's files under prefix, and its page for every other
// path, where the app routes on its own. A nil ui is the embedded app.
func ServeUI(w http.ResponseWriter, r *http.Request, ui fs.FS, prefix string) {
	if ui == nil {
		ui = embeddedUI()
	}
	name := strings.TrimPrefix(path.Clean(strings.TrimPrefix(r.URL.Path, prefix)), "/")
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

// ServiceHealth is one running service as the overview shows it.
type ServiceHealth struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Status string `json:"status"` // ok or not responding
	PID    int    `json:"pid,omitempty"`
}

var healthClient = &http.Client{Timeout: 2 * time.Second}

// Health probes the health endpoint at healthPath of each named service
// that has a URL, all at once, and lists them in the order of names.
func Health(ctx context.Context, names []string, urls map[string]string, healthPath string) []ServiceHealth {
	out := make([]ServiceHealth, 0, len(urls))
	for _, name := range names {
		if u, ok := urls[name]; ok {
			out = append(out, ServiceHealth{Name: name, URL: u, Status: "not responding"})
		}
	}
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if h, ok := ProbeHealth(ctx, out[i].URL+healthPath); ok {
				out[i].Status, out[i].PID = "ok", h.PID
			}
		}()
	}
	wg.Wait()
	return out
}

// ProbeHealth reads a health endpoint.
func ProbeHealth(ctx context.Context, url string) (h local.Health, ok bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return h, false
	}
	res, err := healthClient.Do(req)
	if err != nil {
		return h, false
	}
	defer res.Body.Close()
	return h, res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&h) == nil
}

// Proxies sends requests to services' own APIs, so the console changes
// resources exactly as Terraform and the client libraries do. It keeps one
// reverse proxy per service.
type Proxies struct {
	proxies sync.Map // prefix and base URL -> *httputil.ReverseProxy
}

// Serve sends r to the service at base, with prefix (the console's
// ".../proxy/SERVICE") taken off its path. Escaped segments stay escaped (an
// object named "a/b").
func (p *Proxies) Serve(w http.ResponseWriter, r *http.Request, prefix, base string) {
	key := prefix + "\n" + base
	rp, ok := p.proxies.Load(key)
	if !ok {
		target, err := url.Parse(base)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rp, _ = p.proxies.LoadOrStore(key, &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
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

// WriteJSON answers with v.
func WriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// WriteError answers in the error shape Google's APIs use, so the app reads
// every error the same way, from either console.
func WriteError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}

// ErrStrings are the texts of errs, as a non-nil list.
func ErrStrings(errs []error) []string {
	out := []string{}
	for _, err := range errs {
		out = append(out, err.Error())
	}
	return out
}

// Contains reports whether list has s.
func Contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

package console

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
)

// FrontHeader carries the address people opened the console at (Front's
// origin, like http://localhost:9500) to each cloud behind it, so the cloud
// list sends every link back through Front.
const FrontHeader = "X-Stackyard-Console"

// FrontHealthPath answers whether Front is up, for `stackyard status`.
const FrontHealthPath = "/_stackyard/health"

// FrontService is the service name in Front's health response.
const FrontService = "stackyard-console"

// Front serves every cloud's console on one address: the app's files
// itself, and each cloud's pages and API (/_gcp-local/, /_aws-local/,
// /_github-local/) from whichever cloud is running, found by its run state.
// The clouds keep serving their own consoles too.
type Front struct {
	known   []Cloud  // the clouds; tests replace them
	proxies sync.Map // base URL -> *httputil.ReverseProxy
}

func (f *Front) clouds() []Cloud {
	if f.known != nil {
		return f.known
	}
	return knownClouds()
}

// base is where a cloud's console is served, from its run state, or "" when
// it isn't running.
func (cl Cloud) base() string {
	rs, err := cl.state()
	if err != nil || rs == nil {
		return ""
	}
	return rs.URL(cl.service)
}

func (f *Front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == FrontHealthPath:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"service": FrontService, "status": "ok", "pid": os.Getpid()})
		return
	case strings.HasPrefix(p, AssetPrefix):
		ServeUI(w, r, nil, AssetPrefix)
		return
	case p == "/":
		f.home(w, r)
		return
	}
	for _, cl := range f.clouds() {
		prefix := strings.TrimSuffix(cl.Prefix, "/")
		if p != prefix && !strings.HasPrefix(p, prefix+"/") {
			continue
		}
		base := cl.base()
		if base == "" {
			notRunning(w, cl)
			return
		}
		f.proxy(base).ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// home opens the first running cloud's console, whose front page lists
// every cloud. With none running yet (they're still starting), it says so
// and looks again in a moment.
func (f *Front) home(w http.ResponseWriter, r *http.Request) {
	for _, cl := range f.clouds() {
		if cl.base() != "" {
			http.Redirect(w, r, cl.Prefix, http.StatusFound)
			return
		}
	}
	// Plain text, like the stacks' other errors: a page of its own would be
	// a console screen, drawn in the design studio first.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Refresh", "2")
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprintln(w, "No cloud is running yet. Start them with `stackyard start`. This page looks again every 2 seconds and opens the console once one is up.")
}

func notRunning(w http.ResponseWriter, cl Cloud) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusBadGateway)
	fmt.Fprintf(w, "%s isn't running. Start it with `%s`, then reload.\n", cl.Title, cl.Command)
}

// proxy forwards to a cloud at base, telling it the address the console
// was opened at. A streamed response (github-local's job logs) goes out as
// it arrives: the reverse proxy flushes one with no length at once.
func (f *Front) proxy(base string) *httputil.ReverseProxy {
	if rp, ok := f.proxies.Load(base); ok {
		return rp.(*httputil.ReverseProxy)
	}
	target, _ := url.Parse(base)
	rp, _ := f.proxies.LoadOrStore(base, &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			scheme := "http"
			if pr.In.TLS != nil {
				scheme = "https"
			}
			pr.Out.Header.Set(FrontHeader, scheme+"://"+pr.In.Host)
		},
	})
	return rp.(*httputil.ReverseProxy)
}

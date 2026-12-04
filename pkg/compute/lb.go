package compute

// The load balancers: each forwarding rule with a target proxy listens on a
// local port of its own, as a forwarding rule has an IP of its own, and
// routes each request through its proxy's URL map to a backend.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
)

type listener struct {
	project, rule string // the forwarding rule's project and self link
	port          int
	srv           *http.Server
}

// openListener starts a forwarding rule's load balancer, on the port it had
// before when it's free.
func (s *Service) openListener(project string, r *computepb.ForwardingRule) error {
	if t, ok := parseRef(r.GetTarget()); !ok || (t.Collection != "targetHttpProxies" && t.Collection != "targetHttpsProxies") {
		return nil // nothing gcp-local serves
	}
	link := r.GetSelfLink()
	s.lbMu.Lock()
	defer s.lbMu.Unlock()
	if _, ok := s.listeners[link]; ok {
		return nil
	}
	used := map[int]bool{}
	for _, l := range s.listeners {
		used[l.port] = true
	}
	s.mu.Lock()
	db, err := s.db(project)
	var port int
	if err == nil {
		db.QueryRow(`SELECT port FROM compute_ports WHERE forwarding_rule = ?`, link).Scan(&port)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	var ln net.Listener
	if port != 0 && !used[port] {
		ln, _ = net.Listen("tcp", net.JoinHostPort(s.opts.ListenHost, strconv.Itoa(port)))
	}
	if ln == nil && s.opts.PortBase == 0 {
		if l, err := net.Listen("tcp", net.JoinHostPort(s.opts.ListenHost, "0")); err == nil {
			ln, port = l, l.Addr().(*net.TCPAddr).Port
		}
	}
	for p := s.opts.PortBase; ln == nil && s.opts.PortBase > 0 && p < s.opts.PortBase+1000; p++ {
		if used[p] {
			continue
		}
		if l, err := net.Listen("tcp", net.JoinHostPort(s.opts.ListenHost, strconv.Itoa(p))); err == nil {
			ln, port = l, p
		}
	}
	if ln == nil {
		return fmt.Errorf("no free port for load balancer %s from %d upwards", r.GetName(), s.opts.PortBase)
	}
	s.mu.Lock()
	_, err = db.Exec(`INSERT INTO compute_ports (forwarding_rule, port) VALUES (?, ?) ON CONFLICT (forwarding_rule) DO UPDATE SET port = excluded.port`, link, port)
	s.mu.Unlock()
	if err != nil {
		ln.Close()
		return err
	}
	l := &listener{project: project, rule: link, port: port}
	l.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { s.serveLB(w, req, l) }), ReadHeaderTimeout: time.Minute}
	s.listeners[link] = l
	go l.srv.Serve(ln)
	log.Printf("Load balancer %s (project %s): http://localhost:%d", r.GetName(), project, port)
	return nil
}

// closeListener stops a deleted forwarding rule's load balancer.
func (s *Service) closeListener(link string) {
	s.lbMu.Lock()
	l, ok := s.listeners[link]
	delete(s.listeners, link)
	s.lbMu.Unlock()
	if !ok {
		return
	}
	l.srv.Close()
	s.mu.Lock()
	if db, err := s.db(l.project); err == nil {
		db.Exec(`DELETE FROM compute_ports WHERE forwarding_rule = ?`, link)
	}
	s.mu.Unlock()
}

// LoadBalancer is a running load balancer, as the console lists it.
type LoadBalancer struct {
	Project        string `json:"project"`
	ForwardingRule string `json:"forwardingRule"`
	URL            string `json:"url"`
	region         string
}

// LoadBalancers lists the running load balancers of a project ("" for all).
func (s *Service) LoadBalancers(project string) []LoadBalancer {
	s.lbMu.Lock()
	defer s.lbMu.Unlock()
	out := []LoadBalancer{}
	for _, l := range s.listeners {
		if project != "" && l.project != project {
			continue
		}
		r, _ := parseRef(l.rule)
		out = append(out, LoadBalancer{l.project, r.Name, "http://localhost:" + strconv.Itoa(l.port), r.region()})
	}
	sortLBs(out)
	return out
}

func sortLBs(lbs []LoadBalancer) {
	for i := 1; i < len(lbs); i++ {
		for j := i; j > 0 && lbs[j].Project+lbs[j].ForwardingRule < lbs[j-1].Project+lbs[j-1].ForwardingRule; j-- {
			lbs[j], lbs[j-1] = lbs[j-1], lbs[j]
		}
	}
}

func (s *Service) serveLoadBalancers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"loadBalancers": s.LoadBalancers(r.URL.Query().Get("project"))})
}

// ---- Serving ----

// lbError answers like Google's front end, in plain text.
func lbError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprintln(w, msg)
}

// serveLB routes one request: forwarding rule → target proxy → URL map →
// backend. It reads them on every request, so changes apply at once.
func (s *Service) serveLB(w http.ResponseWriter, req *http.Request, l *listener) {
	rr, _ := parseRef(l.rule)
	rule, err := s.rules.get(rr.Project, rr.region(), rr.Name)
	if err != nil {
		lbError(w, http.StatusNotFound, "This load balancer's forwarding rule is gone.")
		return
	}
	scheme := "http"
	t, _ := parseRef(rule.GetTarget())
	var urlMapRef string
	switch t.Collection {
	case "targetHttpProxies":
		p, err := s.httpProxies.get(t.Project, t.region(), t.Name)
		if err != nil {
			lbError(w, http.StatusBadGateway, "The load balancer's target proxy is gone.")
			return
		}
		urlMapRef = p.GetUrlMap()
	case "targetHttpsProxies":
		p, err := s.tlsProxies.get(t.Project, t.region(), t.Name)
		if err != nil {
			lbError(w, http.StatusBadGateway, "The load balancer's target proxy is gone.")
			return
		}
		urlMapRef, scheme = p.GetUrlMap(), "https" // TLS ends here in Google Cloud; locally it's plain HTTP
	}
	mr, _ := parseRef(urlMapRef)
	m, err := s.urlMaps.get(mr.Project, mr.region(), mr.Name)
	if err != nil {
		lbError(w, http.StatusBadGateway, "The load balancer's URL map is gone.")
		return
	}

	d := route(m, req.Host, req.URL.Path, req.Header, req.URL.Query(), func(n int) int { return rand.IntN(n) })
	if d.Redirect != nil {
		host := req.Host
		if h, _, err := net.SplitHostPort(host); err == nil && d.Redirect.GetHttpsRedirect() {
			host = h // https goes to port 443
		}
		to, code := redirectURL(d, scheme, host, req.URL.Path, req.URL.RawQuery)
		http.Redirect(w, req, to, code)
		return
	}
	if d.Service == "" {
		lbError(w, http.StatusNotFound, "No backend matches this request.")
		return
	}

	out := req.Clone(req.Context())
	out.URL.Path = rewritePath(d, req.URL.Path)
	out.URL.RawPath = ""
	if d.Rewrite.GetHostRewrite() != "" {
		out.Host = d.Rewrite.GetHostRewrite()
	}
	client, _, _ := net.SplitHostPort(req.RemoteAddr)
	if prior := req.Header.Get("X-Forwarded-For"); prior != "" {
		client = prior + ", " + client
	}
	out.Header.Set("X-Forwarded-For", client+", "+localIP)
	out.Header.Set("X-Forwarded-Proto", scheme)
	out.Header.Set("Via", "1.1 google")
	for _, ha := range d.Headers {
		for _, h := range ha.RequestHeadersToRemove {
			out.Header.Del(h)
		}
		for _, h := range ha.RequestHeadersToAdd {
			if h.GetReplace() {
				out.Header.Set(h.GetHeaderName(), h.GetHeaderValue())
			} else {
				out.Header.Add(h.GetHeaderName(), h.GetHeaderValue())
			}
		}
	}
	rw := &headerWriter{ResponseWriter: w, actions: d.Headers}

	target, _ := parseRef(d.Service)
	switch target.Collection {
	case "backendServices":
		s.serveBackendService(rw, out, target, d)
	case "backendBuckets":
		s.serveBackendBucket(rw, out, target)
	default:
		lbError(w, http.StatusBadGateway, "The URL map points at something that isn't a backend service or bucket.")
	}
}

// headerWriter applies response header actions as the response starts.
type headerWriter struct {
	http.ResponseWriter
	actions []*computepb.HttpHeaderAction
	extra   []string // "Name: value" (a backend's custom response headers)
	wrote   bool
}

func (h *headerWriter) WriteHeader(code int) {
	if !h.wrote {
		h.wrote = true
		hdr := h.ResponseWriter.Header()
		for _, line := range h.extra {
			if name, value, ok := strings.Cut(line, ":"); ok {
				hdr.Add(strings.TrimSpace(name), strings.TrimSpace(value))
			}
		}
		for _, ha := range h.actions {
			for _, name := range ha.ResponseHeadersToRemove {
				hdr.Del(name)
			}
			for _, o := range ha.ResponseHeadersToAdd {
				if o.GetReplace() {
					hdr.Set(o.GetHeaderName(), o.GetHeaderValue())
				} else {
					hdr.Add(o.GetHeaderName(), o.GetHeaderValue())
				}
			}
		}
	}
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerWriter) Write(b []byte) (int, error) {
	if !h.wrote {
		h.WriteHeader(http.StatusOK)
	}
	return h.ResponseWriter.Write(b)
}

func (h *headerWriter) Flush() {
	if f, ok := h.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// serveBackendService sends a request to a serverless network endpoint
// group's Cloud Run service or function.
func (s *Service) serveBackendService(w *headerWriter, req *http.Request, target ref, d decision) {
	bs, err := s.backends.get(target.Project, target.region(), target.Name)
	if err != nil {
		lbError(w, http.StatusBadGateway, "The backend service "+target.Name+" is gone.")
		return
	}
	for _, line := range bs.CustomRequestHeaders {
		if name, value, ok := strings.Cut(line, ":"); ok {
			req.Header.Add(strings.TrimSpace(name), strings.TrimSpace(value))
		}
	}
	w.extra = bs.CustomResponseHeaders
	timeout := time.Duration(bs.GetTimeoutSec()) * time.Second
	if d.Timeout > 0 {
		timeout = time.Duration(d.Timeout * float64(time.Second))
	}
	if timeout > 0 {
		ctx, cancel := context.WithTimeout(req.Context(), timeout)
		defer cancel()
		req = req.WithContext(ctx)
	}
	for _, be := range bs.Backends {
		g, ok := parseRef(be.GetGroup())
		if !ok {
			continue
		}
		region := g.region()
		neg, err := s.negs.get(g.Project, region, g.Name)
		if err != nil {
			continue
		}
		var h http.Handler
		var name string
		switch {
		case neg.CloudRun != nil:
			h, name = s.opts.Backends.Run, neg.CloudRun.GetService()
		case neg.CloudFunction != nil:
			h, name = s.opts.Backends.Functions, neg.CloudFunction.GetFunction()
		}
		if h == nil {
			lbError(w, http.StatusBadGateway, "The service behind "+neg.GetName()+" isn't running in gcp-local.")
			return
		}
		req.URL.Path = "/" + g.Project + "/" + region + "/" + name + req.URL.Path
		req.Host = "localhost" // routed by path: a backend reads names from the host too
		h.ServeHTTP(w, req)
		return
	}
	lbError(w, http.StatusBadGateway, "The backend service "+target.Name+" has no serverless network endpoint group to send requests to.")
}

// serveBackendBucket serves a Cloud Storage object: the bucket's main page
// for a path ending in /, and its 404 page for a missing object, as a
// bucket set up as a website.
func (s *Service) serveBackendBucket(w *headerWriter, req *http.Request, target ref) {
	bb, err := s.buckets.get(target.Project, target.region(), target.Name)
	if err != nil {
		lbError(w, http.StatusBadGateway, "The backend bucket "+target.Name+" is gone.")
		return
	}
	if s.opts.Backends.Storage == nil {
		lbError(w, http.StatusBadGateway, "Cloud Storage isn't running in gcp-local.")
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		lbError(w, http.StatusMethodNotAllowed, "A backend bucket serves GET and HEAD.")
		return
	}
	w.extra = bb.CustomResponseHeaders
	bucket := bb.GetBucketName()
	mainPage, notFoundPage := "", ""
	if s.opts.Backends.Website != nil {
		mainPage, notFoundPage, _ = s.opts.Backends.Website(bucket)
	}
	object := strings.TrimPrefix(req.URL.Path, "/")
	if (object == "" || strings.HasSuffix(object, "/")) && mainPage != "" {
		object += mainPage
	}
	get := func(object string, w http.ResponseWriter) {
		r := req.Clone(req.Context())
		r.URL.Path = "/" + bucket + "/" + object
		r.URL.RawPath = ""
		r.URL.RawQuery = ""
		r.Host = "localhost"
		r.Header.Del("Authorization")
		s.opts.Backends.Storage.ServeHTTP(w, r)
	}
	if notFoundPage == "" {
		get(object, w)
		return
	}
	probe := &probeWriter{ResponseWriter: w}
	get(object, probe)
	if probe.missing {
		w.WriteHeader(http.StatusNotFound)
		pw := &statusOverride{ResponseWriter: w}
		get(notFoundPage, pw)
	}
}

// probeWriter passes a response through unless it's a 404, which it drops so
// the bucket's 404 page can be served instead.
type probeWriter struct {
	http.ResponseWriter
	missing bool
}

func (p *probeWriter) WriteHeader(code int) {
	if code == http.StatusNotFound {
		p.missing = true
		return
	}
	p.ResponseWriter.WriteHeader(code)
}

func (p *probeWriter) Write(b []byte) (int, error) {
	if p.missing {
		return len(b), nil
	}
	return p.ResponseWriter.Write(b)
}

// statusOverride writes a body under a status already sent.
type statusOverride struct{ http.ResponseWriter }

func (statusOverride) WriteHeader(int) {}

// Summary describes a running load balancer for the console.
type Summary struct {
	LoadBalancer
	Protocol string   // HTTP or HTTPS (served as plain HTTP locally)
	URLMap   string   // the URL map's name
	Hosts    []string // the hosts its host rules name
}

// Summaries lists a project's running load balancers.
func (s *Service) Summaries(project string) ([]Summary, error) {
	var out []Summary
	for _, lb := range s.LoadBalancers(project) {
		sum := Summary{LoadBalancer: lb}
		rule, err := s.rules.get(lb.Project, lb.region, lb.ForwardingRule)
		if err != nil {
			return nil, err
		}
		t, _ := parseRef(rule.GetTarget())
		var mapRef string
		switch t.Collection {
		case "targetHttpProxies":
			sum.Protocol = "HTTP"
			if p, err := s.httpProxies.get(t.Project, t.region(), t.Name); err == nil {
				mapRef = p.GetUrlMap()
			}
		case "targetHttpsProxies":
			sum.Protocol = "HTTPS"
			if p, err := s.tlsProxies.get(t.Project, t.region(), t.Name); err == nil {
				mapRef = p.GetUrlMap()
			}
		}
		if m, ok := parseRef(mapRef); ok {
			sum.URLMap = m.Name
			if um, err := s.urlMaps.get(m.Project, m.region(), m.Name); err == nil {
				for _, hr := range um.HostRules {
					sum.Hosts = append(sum.Hosts, hr.Hosts...)
				}
			}
		}
		out = append(out, sum)
	}
	return out, nil
}

package compute

// The load balancers: each forwarding rule with a target proxy listens on a
// local port of its own, as a forwarding rule has an IP of its own, and
// routes each request through its proxy's URL map to a backend.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	vmbox "github.com/6cclab/stackyard/pkg/containers/vm"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

type listener struct {
	project, rule string // the forwarding rule's project and self link
	port          int
	https         bool
	internal      bool
	srv           *http.Server
	stop          func()
	protocol      string
	udpHost       string
}

// openListener starts a forwarding rule's load balancer, on the port it had
// before when it's free.
func (s *Service) openListener(project string, r *computepb.ForwardingRule) error {
	target, _ := parseRef(r.GetTarget())
	isHTTP := target.Collection == "targetHttpProxies" || target.Collection == "targetHttpsProxies"
	isNetwork := target.Collection == "serviceAttachments" || r.GetBackendService() != "" || target.Collection == "targetPools" || target.Collection == "targetTcpProxies" || target.Collection == "targetSslProxies"
	if !isHTTP && !isNetwork {
		return nil
	}
	link := r.GetSelfLink()
	s.lbMu.Lock()
	defer s.lbMu.Unlock()
	if _, ok := s.listeners[link]; ok {
		return nil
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
	internal := target.Collection == "serviceAttachments" || strings.HasPrefix(r.GetLoadBalancingScheme(), "INTERNAL")
	host := s.opts.ListenHost
	if internal {
		host = ""
	}
	network := "tcp"
	if isNetwork && r.GetIPProtocol() == "UDP" {
		network = "udp"
	}
	socket, port, err := local.ListenSocket(network, host, port, s.opts.PortBase, func(candidate int) bool {
		for _, active := range s.listeners {
			if active.port == candidate {
				return true
			}
		}
		return false
	})
	if err != nil {
		return fmt.Errorf("load balancer %s: %w", r.GetName(), err)
	}
	s.mu.Lock()
	_, err = db.Exec(`INSERT INTO compute_ports (forwarding_rule, port) VALUES (?, ?) ON CONFLICT (forwarding_rule) DO UPDATE SET port = excluded.port`, link, port)
	s.mu.Unlock()
	if err != nil {
		socket.Close()
		return err
	}
	l := &listener{project: project, rule: link, port: port, internal: internal}
	rr, _ := parseRef(link)
	s.listeners[link] = l
	if isHTTP {
		l.https = target.Collection == "targetHttpsProxies"
		l.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { s.serveLB(w, req, l) }), ReadHeaderTimeout: time.Minute}
		l.stop = func() { l.srv.Close(); socket.Close() }
		ln := socket.(net.Listener)
		if l.https {
			l.srv.TLSConfig = s.tlsConfig(rr)
			go func() { _ = l.srv.ServeTLS(ln, "", "") }()
		} else {
			go func() { _ = l.srv.Serve(ln) }()
		}
	} else {
		l.protocol = network
		ctx, cancel := context.WithCancel(context.Background())
		l.stop = func() { cancel(); socket.Close() }
		if network == "udp" {
			udp := socket.(*net.UDPConn)
			if ip := udp.LocalAddr().(*net.UDPAddr).IP; ip.IsLoopback() {
				l.udpHost = ip.String()
			}
			go s.serveUDP(ctx, udp, l)
		} else {
			ln := socket.(net.Listener)
			if target.Collection == "targetSslProxies" {
				l.protocol = "ssl"
				ln = tls.NewListener(ln, s.tlsConfig(rr))
			}
			go s.serveTCP(ctx, ln, l)
		}
	}
	log.Printf("Load balancer %s (project %s): %s", r.GetName(), project, l.url())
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
	l.stop()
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
	InternalURL    string `json:"internalUrl,omitempty"`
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
		lb := LoadBalancer{Project: l.project, ForwardingRule: r.Name, URL: l.url(), region: r.region()}
		if l.internal {
			lb.InternalURL = l.scheme() + "://" + net.JoinHostPort(vmbox.GuestHost, strconv.Itoa(l.port))
		}
		out = append(out, lb)
	}
	sortLBs(out)
	return out
}

func (l *listener) url() string {
	host := l.udpHost
	if host == "" {
		host = "localhost"
	}
	return l.scheme() + "://" + net.JoinHostPort(host, strconv.Itoa(l.port))
}

func (l *listener) scheme() string {
	if l.protocol != "" {
		return l.protocol
	}
	if l.https {
		return "https"
	}
	return "http"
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
	var urlMapRef string
	if s.opts.Metrics != nil {
		writer := &gcplocal.StatusWriter{ResponseWriter: w}
		w = writer
		defer func() {
			code := max(writer.Code, http.StatusOK)
			s.opts.Metrics(gcplocal.ServiceMetric{Project: rr.Project, Type: "loadbalancing.googleapis.com/https/request_count",
				ResourceType: "https_lb_rule", ResourceLabels: map[string]string{"forwarding_rule_name": rr.Name, "url_map_name": path.Base(urlMapRef), "target_proxy_name": path.Base(rule.GetTarget())},
				Labels: map[string]string{"response_code": strconv.Itoa(code), "response_code_class": strconv.Itoa(code / 100 * 100),
					"protocol": req.Proto, "load_balancing_scheme": rule.GetLoadBalancingScheme(), "cache_result": "DISABLED", "client_country": "", "proxy_continent": ""},
				Value: 1})
		}()
	}
	scheme := "http"
	t, _ := parseRef(rule.GetTarget())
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
		urlMapRef, scheme = p.GetUrlMap(), "https"
	}
	mr, _ := parseRef(urlMapRef)
	m, err := s.urlMaps.get(mr.Project, mr.region(), mr.Name)
	if err != nil {
		lbError(w, http.StatusBadGateway, "The load balancer's URL map is gone.")
		return
	}

	d := route(m, req.Host, req.URL.EscapedPath(), req.Header, req.URL.Query(), s.pick)
	if d.Redirect != nil {
		host := req.Host
		if d.Redirect.GetHttpsRedirect() {
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			destination := d.Redirect.GetHostRedirect()
			if destination == "" {
				destination = host
			}
			if port := s.redirectHTTPSPort(l, destination); port != "" {
				host = net.JoinHostPort(destination, port)
				if d.Redirect.GetHostRedirect() != "" {
					d.Redirect = proto.CloneOf(d.Redirect)
					d.Redirect.HostRedirect = &host
				}
			}
		}
		to, code := redirectURL(d, scheme, host, req.URL.Path, req.URL.RawQuery)
		http.Redirect(w, req, to, code)
		return
	}
	if d.Service == "" {
		lbError(w, http.StatusNotFound, "No backend matches this request.")
		return
	}

	cors := d.Action.GetCorsPolicy()
	out := req.Clone(context.WithValue(context.WithValue(req.Context(), lbURLMapKey{}, m.GetSelfLink()), maskRequestKey{}, maskRequest{req.Host, req.URL.EscapedPath()}))
	rawPath := rewritePath(d, req.URL.EscapedPath())
	if path, err := url.PathUnescape(rawPath); err == nil {
		out.URL.Path, out.URL.RawPath = path, rawPath
	}
	if d.Rewrite.GetPathTemplateRewrite() != "" && d.Captures != nil {
		out.Header.Set("X-Client-Request-Url", req.URL.RequestURI())
		out.Header.Set("X-Envoy-Original-Path", req.URL.RequestURI())
	}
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
	rw := &headerWriter{ResponseWriter: w, actions: d.Headers, cors: cors, request: req}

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
	cors    *computepb.CorsPolicy
	request *http.Request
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
		applyCORS(hdr, h.request, h.cors)
	}
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerWriter) Write(b []byte) (int, error) {
	if !h.wrote {
		h.WriteHeader(http.StatusOK)
	}
	return h.ResponseWriter.Write(b)
}

func (h *headerWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

func (h *headerWriter) Flush() {
	if !h.wrote {
		h.WriteHeader(http.StatusOK)
	}
	if f, ok := h.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// serveBackendService applies service headers and timeout around backend traffic.
func (s *Service) serveBackendService(w *headerWriter, req *http.Request, target ref, d decision) {
	bs, err := s.backends.get(target.Project, target.region(), target.Name)
	if err != nil {
		lbError(w, http.StatusBadGateway, "The backend service "+target.Name+" is gone.")
		return
	}
	if !s.allowArmor(w, w.request, bs.GetEdgeSecurityPolicy()) || !s.allowArmor(w, w.request, bs.GetSecurityPolicy()) || !s.allowIAP(w, req, w.request, bs) {
		return
	}
	if serveLBPreflight(w) {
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
	if s.injectFault(w, req, d.Action.GetFaultInjectionPolicy()) {
		return
	}
	if err := s.mirror(req, d.Action.GetRequestMirrorPolicy()); err != nil {
		lbError(w, http.StatusBadRequest, "The request body could not be read.")
		return
	}
	if bs.GetEnableCDN() && !bs.GetIap().GetEnabled() {
		s.withCDN(w, req, bs.GetId(), bs.GetSelfLink(), bs.GetFingerprint(), serviceCDN(bs.GetCdnPolicy()), func() { s.proxyBackend(w, req, bs, d) })
		return
	}
	s.proxyBackend(w, req, bs, d)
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
	if !s.allowArmor(w, w.request, bb.GetEdgeSecurityPolicy()) {
		return
	}
	if serveLBPreflight(w) {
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
	if bb.GetEnableCdn() {
		s.withCDN(w, req, bb.GetId(), bb.GetSelfLink(), fingerprint(bb), bucketCDN(bb.GetCdnPolicy()), func() { s.serveBucketObject(w, req, bb) })
		return
	}
	s.serveBucketObject(w, req, bb)
}

func (s *Service) serveBucketObject(w *headerWriter, req *http.Request, bb *computepb.BackendBucket) {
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
	Protocol string   // HTTP or HTTPS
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

func serveLBPreflight(w *headerWriter) bool {
	if !isCORSPreflight(w.request, w.cors) {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

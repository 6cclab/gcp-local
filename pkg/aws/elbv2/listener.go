package elbv2

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local"
)

var dialer = local.LocalDialer(10 * time.Second)

// ELB accepts HTTPS target certificates without verifying their chain.
var backendTransport = &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
var backendClient = &http.Client{Transport: backendTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type socket struct {
	account, region, arn, balancer, name, dns, scheme string
	port                                              int // the loopback port
	listenPort                                        int // the port the listener was created with
	secure                                            atomic.Bool
	ln                                                net.Listener
	http                                              *http.Server
	ctx                                               context.Context
	cancel                                            context.CancelFunc
	mu                                                sync.Mutex
	conns                                             map[net.Conn]bool
}

type Endpoint struct {
	ListenerArn string `json:"listenerArn"`
	Name        string `json:"name"`
	DNSName     string `json:"dnsName"`
	URL         string `json:"url"`
	// LoadBalancerArn and Port are the load balancer the listener is on and
	// the port it was created with (URL has the loopback port).
	LoadBalancerArn string `json:"loadBalancerArn"`
	Port            int    `json:"port"`
}

const EndpointsPath = "/_aws-local/elb/listeners"

func (s *Service) Endpoints() []Endpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Endpoint, 0, len(s.listeners))
	for _, l := range s.listeners {
		out = append(out, Endpoint{l.arn, l.name, l.dns, l.scheme + "://127.0.0.1:" + strconv.Itoa(l.port), l.balancer, l.listenPort})
	}
	slices.SortFunc(out, func(a, b Endpoint) int { return compare(a.ListenerArn, b.ListenerArn) })
	return out
}

func (q session) start(r *resource, ln net.Listener) {
	lb := q.items[r.Parent]
	ctx, cancel := context.WithCancel(context.Background())
	l := &socket{account: q.Account, region: q.Region, arn: r.ARN, balancer: lb.ARN, name: lb.Name, dns: lb.Data.str("DNSName"), scheme: "tcp", port: r.LocalPort, listenPort: r.Data.num("Port"), ln: ln, ctx: ctx, cancel: cancel, conns: make(map[net.Conn]bool)}
	q.listeners[l.arn] = l
	l.secure.Store(secure(r.Data.str("Protocol")))
	l.scheme = strings.ToLower(r.Data.str("Protocol"))
	l.ln = &tlsSocketListener{Listener: ln, secure: &l.secure, config: q.listenerTLS(l)}
	if httpProtocol(r.Data.str("Protocol")) {
		l.http = &http.Server{ReadHeaderTimeout: 10 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { q.serveHTTP(l, w, r) }),
			ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
				if tlsConn, ok := conn.(*tls.Conn); ok {
					conn = tlsConn.NetConn()
				}
				return context.WithValue(ctx, connectionKey{}, conn)
			},
		}
		go func() { _ = l.http.Serve(l.ln) }()
	} else {
		go q.accept(l)
	}
}

func (s *Service) stop(arn string) {
	l := s.listeners[arn]
	delete(s.listeners, arn)
	l.cancel()
	l.ln.Close()
	if l.http != nil {
		l.http.Close()
	}
	l.mu.Lock()
	for conn := range l.conns {
		conn.Close()
	}
	l.mu.Unlock()
	for key, flow := range s.authFlows {
		if flow.listener == arn {
			delete(s.authFlows, key)
		}
	}
	for key, session := range s.authSessions {
		if session.listener == arn {
			delete(s.authSessions, key)
		}
	}
}

func (s *Service) snapshot(ctx context.Context, l *socket) (resources, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.listeners[l.arn] != l {
		return nil, net.ErrClosed
	}
	db, err := s.dbs.For(l.account)
	if err != nil {
		return nil, err
	}
	return load(ctx, db, l.region)
}

type connectionKey struct{}

func (s *Service) serveHTTP(l *socket, w http.ResponseWriter, r *http.Request) {
	items, err := s.snapshot(r.Context(), l)
	if err != nil {
		http.Error(w, "Service Unavailable", 503)
		return
	}
	listener := items[l.arn]
	lb := items[l.balancer]
	entry := accessEntry{start: s.now(), kind: "http", balancer: strings.SplitN(l.balancer, ":loadbalancer/", 2)[1],
		client: r.RemoteAddr, agent: r.UserAgent(), trace: r.Header.Get("X-Amzn-Trace-Id"), received: max(0, r.ContentLength), priority: "0"}
	if r.TLS != nil {
		entry.kind, entry.cipher, entry.tlsVersion, entry.domain = "https", tls.CipherSuiteName(r.TLS.CipherSuite), strings.ReplaceAll(tls.VersionName(r.TLS.Version), " ", "v"), ""
		if conn, ok := r.Context().Value(connectionKey{}).(*listenerConn); ok {
			entry.certificate, entry.domain, entry.connection = conn.certificate, conn.serverName, conn.trace
		}
		if r.TLS.DidResume {
			entry.certificate = "session-reused"
		}
	}
	host := r.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(listener.Data.num("Port")))
	}
	entry.request = r.Method + " " + entry.kind + "://" + host + r.URL.RequestURI() + " " + r.Proto
	if lb.Attributes["access_logs.s3.enabled"] == "true" {
		response := &logResponse{ResponseWriter: w}
		w = response
		defer func() {
			entry.end, entry.status, entry.sent = s.now(), response.status, response.bytes
			if entry.actions == "redirect" {
				entry.redirect = response.Header().Get("Location")
			}
			s.bufferAccessLog(l, lb, entry)
		}()
	}
	if lb.Attributes["routing.http.drop_invalid_header_fields.enabled"] == "true" {
		for name := range r.Header {
			if !validALBHeader.MatchString(name) {
				r.Header.Del(name)
			}
		}
	}
	if r.URL.Path == "/oauth2/idpresponse" {
		s.authCallback(l, w, r)
		return
	}
	// Only the load balancer sets identity headers forwarded to a backend.
	for _, name := range []string{"X-Amzn-Oidc-Data", "X-Amzn-Oidc-Identity", "X-Amzn-Oidc-Accesstoken"} {
		r.Header.Del(name)
	}
	q := session{Service: s, ctx: l.ctx, Caller: protocol.Caller{Account: l.account, Region: l.region}, items: items}
	actions, priority := q.matchedActions(listener, r)
	entry.priority = priority
	for _, a := range actions {
		action := a.str("Type")
		if strings.HasPrefix(action, "authenticate-") {
			action = "authenticate"
		}
		if entry.actions != "" {
			entry.actions += ","
		}
		entry.actions += action
		switch a.str("Type") {
		case "fixed-response":
			d := a.obj("FixedResponseConfig")
			code, _ := strconv.Atoi(d.str("StatusCode"))
			content := d.str("ContentType")
			if content == "" {
				content = "text/plain"
			}
			w.Header().Set("Content-Type", content)
			w.WriteHeader(code)
			io.WriteString(w, d.str("MessageBody"))
			return
		case "redirect":
			redirect(w, r, a.obj("RedirectConfig"))
			return
		case "forward":
			group, t := q.destination(a, w, r, r.RemoteAddr)
			if t == nil {
				http.Error(w, "Service Unavailable", 503)
				return
			}
			entry.group = group.ARN
			if group.Data.str("TargetType") == "lambda" {
				if err := s.serveLambda(w, r, group, deref(t.Description.Id)); err != nil {
					http.Error(w, "Bad Gateway", 502)
				}
			} else {
				entry.target = net.JoinHostPort(t.Host, targetPort(t.Description))
				s.proxyHTTP(q.Caller, w, r, lb, listener, group, t, &entry)
			}
			return
		case "authenticate-cognito", "authenticate-oidc":
			if !s.authenticate(l, w, r, a) {
				return
			}
		}
	}
	http.Error(w, "Service Unavailable", 503)
}

func (s *Service) pick(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts.Pick(n)
}

func (s *Service) sign(value string) string {
	mac := hmac.New(sha256.New, s.authKey[:])
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) stickyValue(r *http.Request, name, scope string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	data, signature, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(signature), []byte(s.sign(scope+"."+data))) {
		return ""
	}
	clear, err := base64.RawURLEncoding.DecodeString(data)
	if err != nil {
		return ""
	}
	expires, value, ok := strings.Cut(string(clear), ":")
	exp, err := strconv.ParseInt(expires, 10, 64)
	if !ok || err != nil || exp <= s.now().Unix() {
		return ""
	}
	return value
}

func (s *Service) setSticky(w http.ResponseWriter, name, scope, value string, ttl int) {
	if ttl <= 0 {
		return
	}
	until := s.now().Add(duration(ttl))
	data := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(until.Unix(), 10) + ":" + value))
	http.SetCookie(w, &http.Cookie{Name: name, Value: data + "." + s.sign(scope+"."+data), Path: "/", HttpOnly: true, MaxAge: ttl})
}

func (q session) destination(a fields, w http.ResponseWriter, r *http.Request, remote string) (*resource, *target) {
	choices := groups(a)
	total := 0
	for _, g := range choices {
		total += g.weight
	}
	if total == 0 {
		return nil, nil
	}
	var selected string
	sticky := a.obj("ForwardConfig").obj("TargetGroupStickinessConfig")
	groupScope, _ := json.Marshal(choicesARNs(choices))
	if r != nil && sticky.flag("Enabled") {
		wanted := q.stickyValue(r, "AWSALBTG", string(groupScope))
		if slices.ContainsFunc(choices, func(g weightedGroup) bool { return g.arn == wanted && g.weight > 0 }) {
			selected = wanted
		}
	}
	if selected == "" {
		draw := 0
		if len(choices) > 1 {
			draw = q.pick(total)
		}
		for _, g := range choices {
			draw -= g.weight
			if draw < 0 {
				selected = g.arn
				break
			}
		}
		if w != nil && sticky.flag("Enabled") {
			q.setSticky(w, "AWSALBTG", string(groupScope), selected, sticky.num("DurationSeconds"))
		}
	}
	g := q.items[selected]
	if g == nil {
		return g, nil
	}
	var live []*target
	for _, t := range g.Targets {
		if t.State == "healthy" || !g.Data.flag("HealthCheckEnabled") && t.State != "draining" {
			host, reason := q.targetHost(q.ctx, q.Caller, g, t.Description)
			if reason != "" {
				continue
			}
			resolved := *t
			resolved.Host = host
			live = append(live, &resolved)
		}
	}
	if len(live) == 0 {
		return g, nil
	}
	if len(live) == 1 {
		return g, live[0]
	}
	stick := r != nil && g.Attributes["stickiness.enabled"] == "true" && g.Attributes["stickiness.type"] == "lb_cookie"
	if stick {
		key := q.stickyValue(r, "AWSALB", g.ARN)
		if i := slices.IndexFunc(live, func(t *target) bool { return targetKey(t.Description) == key }); i >= 0 {
			return g, live[i]
		}
	}
	if r != nil && g.Attributes["stickiness.enabled"] == "true" && g.Attributes["stickiness.type"] == "app_cookie" {
		if cookie, err := r.Cookie(g.Attributes["stickiness.app_cookie.cookie_name"]); err == nil {
			key := q.stickyValue(r, appStickyName, g.ARN+"."+cookie.Value)
			if i := slices.IndexFunc(live, func(t *target) bool { return targetKey(t.Description) == key }); i >= 0 {
				return g, live[i]
			}
		}
	}
	t := live[q.targetIndex(g, remote, len(live))]
	if stick {
		ttl, _ := strconv.Atoi(g.Attributes["stickiness.lb_cookie.duration_seconds"])
		q.setSticky(w, "AWSALB", g.ARN, targetKey(t.Description), ttl)
	}
	return g, t
}

func choicesARNs(choices []weightedGroup) []string {
	out := make([]string, 0, len(choices))
	for _, g := range choices {
		out = append(out, g.arn)
	}
	return out
}

func address(t *target) string {
	return net.JoinHostPort(backendAddress(t, t.Host, targetPort(t.Description)))
}

func (s *Service) proxyHTTP(caller protocol.Caller, w http.ResponseWriter, r *http.Request, lb, listener, g *resource, t *target, entry *accessEntry) {
	proxy := httputil.ReverseProxy{
		Transport: s.targetTransport(caller, g, t.Description),
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = strings.ToLower(g.Data.str("Protocol"))
			p.Out.URL.Host = address(t)
			proxyHeaders(p, lb, listener)
		},
		ModifyResponse: func(response *http.Response) error {
			entry.backendStatus = strconv.Itoa(response.StatusCode)
			s.appSticky(w, g, t, response)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { http.Error(w, "Bad Gateway", 502) },
	}
	proxy.ServeHTTP(w, r)
}

func (s *Service) accept(l *socket) {
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			return
		}
		l.mu.Lock()
		if l.ctx.Err() != nil {
			l.mu.Unlock()
			conn.Close()
			return
		}
		l.conns[conn] = true
		l.mu.Unlock()
		go s.forwardTCP(l, conn)
	}
}

func (s *Service) forwardTCP(l *socket, client net.Conn) {
	defer func() {
		client.Close()
		l.mu.Lock()
		delete(l.conns, client)
		l.mu.Unlock()
	}()
	if tlsClient, ok := client.(*tls.Conn); ok {
		ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
		err := tlsClient.HandshakeContext(ctx)
		cancel()
		if err != nil {
			return
		}
	}
	items, err := s.snapshot(l.ctx, l)
	if err != nil {
		return
	}
	q := session{Service: s, ctx: l.ctx, Caller: protocol.Caller{Account: l.account, Region: l.region}, items: items}
	actions := orderedActions(items[l.arn].Data.list("DefaultActions"))
	if len(actions) == 0 {
		return
	}
	group, t := q.destination(actions[0], nil, nil, client.RemoteAddr().String())
	if t == nil {
		return
	}
	host, port := backendAddress(t, t.Host, targetPort(t.Description))
	backend, err := s.dialTarget(l.ctx, q.Caller, group, t.Description, host, port)
	if err != nil {
		return
	}
	defer backend.Close()
	stop := context.AfterFunc(l.ctx, func() { backend.Close() })
	defer stop()
	done := make(chan struct{})
	copyHalf := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err != nil {
			dst.Close()
			src.Close()
			return
		}
		if tcp, ok := dst.(interface{ CloseWrite() error }); ok {
			tcp.CloseWrite()
		}
	}
	go func() { defer close(done); copyHalf(backend, client) }()
	copyHalf(client, backend)
	<-done
}

func (s *Service) targetIndex(g *resource, remote string, n int) int {
	if g.Attributes["stickiness.enabled"] == "true" && g.Attributes["stickiness.type"] == "source_ip" {
		host, _, _ := net.SplitHostPort(remote)
		hash := fnv.New32a()
		hash.Write([]byte(host))
		return int(hash.Sum32() % uint32(n))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.roundRobin[g.ARN]
	s.roundRobin[g.ARN] = i + 1
	return int(i % uint64(n))
}

func requestPort(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		return port
	}
	if r.TLS != nil {
		return "443"
	}
	return "80"
}

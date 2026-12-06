package compute

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/net/http2"
)

type lbTraffic struct {
	cache           map[cdnKey]cdnEntry
	cacheGeneration uint64
	mu              sync.Mutex
	tickMu          sync.Mutex
	armor           map[armorKey]armorCounter
	randomMu        sync.Mutex
	health          map[probeKey]probeState
	selections      map[uint64]*backendSelection
}

type backendSelection struct {
	window  time.Time
	rates   map[string]int
	groups  map[string]string
	current map[string]float64
	active  map[string]int
}

func (s *Service) pick(n int) int {
	s.traffic.randomMu.Lock()
	defer s.traffic.randomMu.Unlock()
	return s.opts.Random(n)
}

func (s *Service) chance(percent float64) bool {
	return percent >= 100 || percent > 0 && float64(s.pick(1_000_000)) < percent*10_000
}

func sleepRequest(ctx context.Context, duration time.Duration) error {
	t := time.NewTimer(duration)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func computeDuration(d *computepb.Duration) time.Duration {
	return time.Duration(d.GetSeconds())*time.Second + time.Duration(d.GetNanos())
}

func corsOrigin(p *computepb.CorsPolicy, origin string) string {
	if p == nil || p.GetDisabled() || origin == "" {
		return ""
	}
	if slices.Contains(p.AllowOrigins, origin) {
		return origin
	}
	if slices.Contains(p.AllowOrigins, "*") {
		if p.GetAllowCredentials() {
			return origin
		}
		return "*"
	}
	for _, pattern := range p.AllowOriginRegexes {
		if re, err := regexp.Compile("^(?:" + pattern + ")$"); err == nil && re.MatchString(origin) {
			return origin
		}
	}
	return ""
}

func isCORSPreflight(req *http.Request, policy *computepb.CorsPolicy) bool {
	return policy != nil && !policy.GetDisabled() && req.Method == http.MethodOptions &&
		req.Header.Get("Access-Control-Request-Method") != "" && req.Header.Get("Origin") != ""
}

func applyCORS(h http.Header, req *http.Request, policy *computepb.CorsPolicy) {
	if policy == nil || policy.GetDisabled() {
		return
	}
	for _, name := range []string{"Allow-Origin", "Allow-Credentials", "Allow-Methods", "Allow-Headers", "Expose-Headers", "Max-Age"} {
		h.Del("Access-Control-" + name)
	}
	h.Add("Vary", "Origin")
	origin := corsOrigin(policy, req.Header.Get("Origin"))
	method := req.Header.Get("Access-Control-Request-Method")
	preflight := isCORSPreflight(req, policy)
	if preflight {
		h.Add("Vary", "Access-Control-Request-Method, Access-Control-Request-Headers")
		methodAllowed := slices.Contains(policy.AllowMethods, method) || slices.Contains(policy.AllowMethods, "*")
		if !methodAllowed {
			origin = ""
		}
		for name := range strings.SplitSeq(req.Header.Get("Access-Control-Request-Headers"), ",") {
			name = strings.TrimSpace(name)
			if name != "" && !slices.ContainsFunc(policy.AllowHeaders, func(header string) bool {
				return header == "*" || strings.EqualFold(header, name)
			}) {
				origin = ""
			}
		}
	}
	if origin != "" {
		h.Set("Access-Control-Allow-Origin", origin)
		if policy.GetAllowCredentials() {
			h.Set("Access-Control-Allow-Credentials", "true")
		}
		if preflight {
			h.Set("Access-Control-Allow-Methods", strings.Join(policy.AllowMethods, ", "))
			h.Set("Access-Control-Allow-Headers", strings.Join(policy.AllowHeaders, ", "))
			if policy.GetMaxAge() > 0 {
				h.Set("Access-Control-Max-Age", strconv.Itoa(int(policy.GetMaxAge())))
			}
		} else if len(policy.ExposeHeaders) > 0 {
			h.Set("Access-Control-Expose-Headers", strings.Join(policy.ExposeHeaders, ", "))
		}
	}
}

func affinity(bs *computepb.BackendService, req *http.Request) (key string, cookie *http.Cookie) {
	hash := bs.GetConsistentHash()
	var name, path string
	var ttl time.Duration
	switch bs.GetSessionAffinity() {
	case "CLIENT_IP":
		key, _, _ = net.SplitHostPort(req.RemoteAddr)
		if key == "" {
			key = req.RemoteAddr
		}
		return key, nil
	case "GENERATED_COOKIE":
		name, path = "GCLB", "/"
		ttl = time.Duration(bs.GetAffinityCookieTtlSec()) * time.Second
	case "HEADER_FIELD":
		return req.Header.Get(hash.GetHttpHeaderName()), nil
	case "HTTP_COOKIE":
		name = hash.GetHttpCookie().GetName()
		path = hash.GetHttpCookie().GetPath()
		ttl = computeDuration(hash.GetHttpCookie().GetTtl())
	default:
		if name = hash.GetHttpCookie().GetName(); name != "" {
			path = hash.GetHttpCookie().GetPath()
			ttl = computeDuration(hash.GetHttpCookie().GetTtl())
		} else {
			return req.Header.Get(hash.GetHttpHeaderName()), nil
		}
	}
	if name == "" {
		return "", nil
	}
	if c, err := req.Cookie(name); err == nil && c.Value != "" {
		return c.Value, nil
	}
	if bs.GetSessionAffinity() != "GENERATED_COOKIE" && hash.GetHttpCookie().GetTtl() == nil {
		return "", nil
	}
	var value [16]byte
	rand.Read(value[:])
	key = hex.EncodeToString(value[:])
	if path == "" {
		path = "/"
	}
	return key, &http.Cookie{Name: name, Value: key, Path: path, MaxAge: int(ttl / time.Second), HttpOnly: true}
}

func hashAffinity(key string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	// Mix the FNV result so similar endpoint names and virtual-node suffixes
	// do not cluster at adjacent points on the hash ring.
	value := h.Sum64()
	value = (value ^ (value >> 33)) * 0xff51afd7ed558ccd
	value = (value ^ (value >> 33)) * 0xc4ceb9fe1a85ec53
	return value ^ (value >> 33)
}

func affinityEndpoint(key, policy string, endpoints []lbEndpoint, ringSize int64) int {
	if len(endpoints) <= 1 {
		return 0
	}
	value := hashAffinity(key)
	if policy == "MAGLEV" && len(endpoints) <= 65537 {
		return maglevEndpoint(value, endpoints)
	}
	type point struct {
		hash     uint64
		endpoint int
	}
	var ring []point
	perEndpoint := int(min(8192, max(1024, ringSize))) / len(endpoints)
	for i, ep := range endpoints {
		for j := 0; j < max(1, int(float64(perEndpoint)*ep.capacity)); j++ {
			ring = append(ring, point{hashAffinity(ep.key() + "#" + strconv.Itoa(j)), i})
		}
	}
	sort.Slice(ring, func(i, j int) bool { return ring[i].hash < ring[j].hash })
	index := sort.Search(len(ring), func(i int) bool { return ring[i].hash >= value })
	return ring[index%len(ring)].endpoint
}

func maglevEndpoint(hash uint64, endpoints []lbEndpoint) int {
	const size = 65537
	target := int(hash % size)
	occupied := make([]bool, size)
	offsets := make([]int, len(endpoints))
	skips := make([]int, len(endpoints))
	next := make([]int, len(endpoints))
	order := make([]int, len(endpoints))
	for i, ep := range endpoints {
		offsets[i] = int(hashAffinity(ep.key()+"#offset") % size)
		skips[i] = int(hashAffinity(ep.key()+"#skip")%(size-1)) + 1
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool { return endpoints[order[i]].key() < endpoints[order[j]].key() })
	for {
		for _, i := range order {
			slot := (offsets[i] + next[i]*skips[i]) % size
			for occupied[slot] {
				next[i]++
				slot = (offsets[i] + next[i]*skips[i]) % size
			}
			if slot == target {
				return i
			}
			occupied[slot] = true
			next[i]++
		}
	}
}

func (s *Service) chooseEndpoint(bs *computepb.BackendService, endpoints []lbEndpoint, affinityKey string) (lbEndpoint, func()) {
	policy := bs.GetLocalityLbPolicy()
	index := 0
	s.traffic.mu.Lock()
	defer s.traffic.mu.Unlock()
	if s.traffic.selections == nil {
		s.traffic.selections = map[uint64]*backendSelection{}
	}
	state := s.traffic.selections[bs.GetId()]
	if state == nil {
		state = &backendSelection{current: map[string]float64{}, active: map[string]int{}, rates: map[string]int{}, groups: map[string]string{}}
		s.traffic.selections[bs.GetId()] = state
	}
	state.startWindow(s.opts.Now())
	endpoints = availableCapacity(endpoints, bs.Backends, state.rates, state.active, state.groups)
	if len(endpoints) == 0 {
		return lbEndpoint{}, nil
	}
	if affinityKey != "" {
		index = affinityEndpoint(affinityKey, policy, endpoints, bs.GetConsistentHash().GetMinimumRingSize())
	}
	if affinityKey == "" && len(endpoints) > 1 {
		switch {
		case policy == "RANDOM":
			var total float64
			for _, ep := range endpoints {
				total += ep.capacity
			}
			ticket := total * float64(s.pick(1_000_000)) / 1_000_000
			for i, ep := range endpoints {
				index = i
				ticket -= ep.capacity
				if ticket < 0 {
					break
				}
			}
		case policy == "LEAST_REQUEST" || (policy == "" && endpoints[0].mode == "CONNECTION"):
			start := s.pick(len(endpoints))
			score := math.Inf(1)
			for i := range endpoints {
				i = (i + start) % len(endpoints)
				ep := endpoints[i]
				load := float64(state.active[ep.key()]+1) / ep.capacity
				if load < score {
					score = load
					index = i
				}
			}
		default:
			var total float64
			best := math.Inf(-1)
			for i, ep := range endpoints {
				key := ep.key()
				state.current[key] += ep.capacity
				total += ep.capacity
				if state.current[key] > best {
					index, best = i, state.current[key]
				}
			}
			state.current[endpoints[index].key()] -= total
		}
	}
	ep := endpoints[index]
	key := ep.key()
	state.active[key]++
	state.rates[key]++
	state.groups[key] = ep.group
	return ep, func() {
		s.traffic.mu.Lock()
		defer s.traffic.mu.Unlock()
		state.active[key]--
		if state.active[key] == 0 {
			delete(state.active, key)
		}
	}
}

func retryable(p *computepb.HttpRetryPolicy, code int, err error) bool {
	var stream http2.StreamError
	for _, condition := range p.GetRetryConditions() {
		switch condition {
		case "5xx":
			if err != nil || code >= 500 && code <= 599 {
				return true
			}
		case "gateway-error":
			if err != nil || code == 502 || code == 503 || code == 504 {
				return true
			}
		case "connect-failure":
			var op *net.OpError
			if errors.As(err, &op) && op.Op == "dial" {
				return true
			}
		case "retriable-4xx":
			if code == http.StatusConflict {
				return true
			}
		case "refused-stream":
			if errors.As(err, &stream) && stream.Code == http2.ErrCodeRefusedStream || err != nil && strings.Contains(err.Error(), "REFUSED_STREAM") {
				return true
			}
		}
	}
	return false
}

var errRetryBackend = errors.New("retry backend response")

var lbTransport = &http.Transport{
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	TLSHandshakeTimeout: 10 * time.Second,
	MaxIdleConns:        100, IdleConnTimeout: 90 * time.Second,
	DisableCompression: true,
}

var lbHTTP2Transport = &http2.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableCompression: true}

func replayBody(req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody || req.GetBody != nil {
		return nil
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return err
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	req.Body, _ = req.GetBody()
	return nil
}

func cloneAttempt(req *http.Request, ctx context.Context) *http.Request {
	out := req.Clone(ctx)
	if req.GetBody != nil {
		out.Body, _ = req.GetBody()
	}
	return out
}

type maskRequestKey struct{}

type maskRequest struct{ host, path string }

type serverlessTarget struct {
	handler http.Handler
	prefix  string
}

func (s *Service) serverlessBackends(bs *computepb.BackendService, req *http.Request) ([]lbEndpoint, map[string]serverlessTarget) {
	var endpoints []lbEndpoint
	targets := map[string]serverlessTarget{}
	for _, be := range bs.Backends {
		g, ok := parseRef(be.GetGroup())
		if !ok || g.Collection != "networkEndpointGroups" || !strings.HasPrefix(g.Scope, "regions/") || backendCapacityScaler(be) == 0 {
			continue
		}
		region := g.region()
		neg, err := s.negs.get(g.Project, region, g.Name)
		if err != nil {
			continue
		}
		var handler http.Handler
		var name, mask, variable string
		switch {
		case neg.CloudRun != nil:
			handler, name, mask, variable = s.opts.Backends.Run, neg.CloudRun.GetService(), neg.CloudRun.GetUrlMask(), "service"
		case neg.CloudFunction != nil:
			handler, name, mask, variable = s.opts.Backends.Functions, neg.CloudFunction.GetFunction(), neg.CloudFunction.GetUrlMask(), "function"
		}
		if mask != "" {
			source, _ := req.Context().Value(maskRequestKey{}).(maskRequest)
			name = maskedService(mask, source.host, source.path, variable)
		}
		if handler != nil && name != "" {
			ep := lbEndpoint{group: be.GetGroup(), addr: name, mode: be.GetBalancingMode(), capacity: backendCapacityScaler(be)}
			endpoints = append(endpoints, ep)
			targets[ep.key()] = serverlessTarget{handler, "/" + g.Project + "/" + region + "/" + name}
		}
	}
	return endpoints, targets
}

func (s *Service) proxyBackend(w *headerWriter, req *http.Request, bs *computepb.BackendService, d decision) {
	retry := d.Action.GetRetryPolicy()
	attempts := uint64(1)
	if retry != nil {
		attempts += uint64(max(1, retry.GetNumRetries()))
	}
	if attempts > 1 {
		if err := replayBody(req); err != nil {
			lbError(w, http.StatusBadRequest, "The request body could not be read.")
			return
		}
	}
	available, serverless := s.serverlessBackends(bs, req)
	healthy := slices.Clone(available)
	checks := s.checksFor(bs)
	for _, ep := range s.endpoints(req.Context(), bs, false) {
		if ep.addr == "" {
			continue
		}
		if s.endpointHealthy(bs, ep, checks) {
			healthy = append(healthy, ep)
		}
		if !ep.hybrid {
			available = append(available, ep)
		}
	}
	if len(healthy) > 0 {
		available = healthy
	}
	if len(available) == 0 {
		lbError(w, http.StatusBadGateway, "The backend service has no reachable endpoints.")
		return
	}
	key, cookie := affinity(bs, req)
	pool := slices.Clone(available)
	for i := uint64(0); i < attempts; i++ {
		ep, done := s.chooseEndpoint(bs, pool, key)
		if done == nil && len(pool) < len(available) {
			ep, done = s.chooseEndpoint(bs, available, key)
		}
		if done == nil {
			lbError(w, http.StatusServiceUnavailable, "All load balancer backends are at capacity.")
			return
		}
		again := func() bool {
			defer done()
			if target, ok := serverless[ep.key()]; ok {
				s.proxyServerless(w, req, target.handler, target.prefix, retry, attempts-i)
				return false
			}
			return s.proxyEndpoint(w, req, bs, ep, retry, i+1 < attempts, cookie)
		}()
		if !again {
			return
		}
		pool = slices.DeleteFunc(pool, func(other lbEndpoint) bool { return other.key() == ep.key() })
		if len(pool) == 0 {
			pool = slices.Clone(available)
		}
	}
}

func (s *Service) proxyEndpoint(w *headerWriter, req *http.Request, bs *computepb.BackendService, ep lbEndpoint, retry *computepb.HttpRetryPolicy, mayRetry bool, cookie *http.Cookie) bool {
	ctx := req.Context()
	if timeout := computeDuration(retry.GetPerTryTimeout()); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out := cloneAttempt(req, ctx)
	scheme := "http"
	var transport http.RoundTripper = lbTransport
	switch bs.GetProtocol() {
	case "HTTPS":
		scheme = "https"
	case "HTTP2":
		scheme, transport = "https", lbHTTP2Transport
	}
	target := &url.URL{Scheme: scheme, Host: ep.addr}
	again := false
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Director: func(r *http.Request) {
			r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
			// A nil value keeps ReverseProxy from appending another client address.
			r.RemoteAddr = ""
		},
		ModifyResponse: func(resp *http.Response) error {
			if mayRetry && req.Context().Err() == nil && retryable(retry, resp.StatusCode, nil) {
				return errRetryBackend
			}
			if cookie != nil {
				resp.Header.Add("Set-Cookie", cookie.String())
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if mayRetry && req.Context().Err() == nil && (errors.Is(err, errRetryBackend) || errors.Is(err, context.DeadlineExceeded) || retryable(retry, 0, err)) {
				again = true
				return
			}
			code := http.StatusBadGateway
			if errors.Is(err, context.DeadlineExceeded) {
				code = http.StatusGatewayTimeout
			}
			lbError(w, code, "The backend request failed.")
		},
	}
	proxy.ServeHTTP(w, out)
	return again
}

func (s *Service) proxyServerless(w *headerWriter, req *http.Request, handler http.Handler, prefix string, retry *computepb.HttpRetryPolicy, attempts uint64) {
	for i := uint64(0); i < attempts; i++ {
		ctx := req.Context()
		cancel := func() {}
		if timeout := computeDuration(retry.GetPerTryTimeout()); timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
		}
		out := cloneAttempt(req, ctx)
		out.URL.RawPath = prefix + out.URL.EscapedPath()
		out.URL.Path = prefix + out.URL.Path
		out.Host = "localhost"
		if i+1 == attempts {
			handler.ServeHTTP(w, out)
			cancel()
			return
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, out)
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		cancel()
		if req.Context().Err() == nil && (timedOut || retryable(retry, res.Code, nil)) {
			continue
		}
		for k, values := range res.Header() {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(res.Code)
		w.Write(res.Body.Bytes())
		return
	}
}

type discardedResponse struct{ headers http.Header }

func (w discardedResponse) Header() http.Header       { return w.headers }
func (discardedResponse) WriteHeader(int)             {}
func (discardedResponse) Write(b []byte) (int, error) { return len(b), nil }

func (s *Service) mirror(req *http.Request, policy *computepb.RequestMirrorPolicy) error {
	if policy == nil || policy.MirrorPercent != nil && !s.chance(policy.GetMirrorPercent()) {
		return nil
	}
	target, ok := parseRef(policy.GetBackendService())
	if !ok {
		return nil
	}
	if err := replayBody(req); err != nil {
		return err
	}
	shadow := cloneAttempt(req, context.WithoutCancel(req.Context()))
	if host, port, err := net.SplitHostPort(shadow.Host); err == nil {
		shadow.Host = net.JoinHostPort(host+"-shadow", port)
	} else {
		shadow.Host += "-shadow"
	}
	go s.serveBackendService(&headerWriter{ResponseWriter: discardedResponse{make(http.Header)}}, shadow, target, decision{})
	return nil
}

func (s *Service) injectFault(w http.ResponseWriter, req *http.Request, policy *computepb.HttpFaultInjection) bool {
	if delay := policy.GetDelay(); s.chance(delay.GetPercentage()) {
		if err := s.opts.Sleep(req.Context(), computeDuration(delay.GetFixedDelay())); err != nil {
			lbError(w, http.StatusGatewayTimeout, "The request timed out.")
			return true
		}
	}
	if abort := policy.GetAbort(); s.chance(abort.GetPercentage()) {
		code := int(abort.GetHttpStatus())
		if code >= 200 && code <= 599 {
			lbError(w, code, "The load balancer injected an abort.")
			return true
		}
	}
	return false
}

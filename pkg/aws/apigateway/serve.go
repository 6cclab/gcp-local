package apigateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/edge"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const maxRequest = 10 << 20 // API Gateway's payload limit

var userPath = regexp.MustCompile(`^/restapis/([a-z0-9]{10})/([^/]+)/_user_request_(/.*)?$`)

// RegisterHTTP serves deployed stages on the edge.
func (s *Service) RegisterHTTP(e *edge.Edge) {
	s.RegisterGateways(e, true, false)
}

// RegisterGateways installs shared execute-api routing for both API protocols,
// the @connections API of WebSocket APIs, and custom domain names.
func (s *Service) RegisterGateways(e *edge.Edge, rest, httpAPI bool) {
	if !rest && !httpAPI {
		return
	}
	// The @connections API is signed as execute-api, so IAM checks it as that.
	connections := e.ServiceHTTP("execute-api", http.HandlerFunc(s.serveConnections))
	route := func(w http.ResponseWriter, r *http.Request) {
		if httpAPI && isConnectionsPath(r.URL.Path) {
			connections.ServeHTTP(w, r)
			return
		}
		if httpAPI && s.serveHTTPAPI(w, r) {
			return
		}
		if rest {
			s.serveStage(w, r)
			return
		}
		writeMessage(w, 404, "Not Found")
	}
	// A signed request that asks for a fresh response (Cache-Control:
	// max-age=0) is the one execute-api:InvalidateCache can allow, so it goes
	// through the edge's caller and signature checks.
	checked := e.ServiceHTTP("execute-api", http.HandlerFunc(route))
	signed := func(r *http.Request) bool {
		return rest && asksToInvalidate(r.Header) && strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256")
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if signed(r) {
			checked.ServeHTTP(w, r)
			return
		}
		route(w, r)
	})
	e.HandleHost(gateway.IsExecuteAPIHost, h)
	e.HandlePathPrefix(gateway.ExecuteAPIPrefix, h)
	if rest {
		e.HandlePath(userPath.MatchString, http.HandlerFunc(s.serveStage))
	}
	e.HandleHost(func(host string) bool { _, ok := s.domainOfHost(host); return ok }, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := strings.Cut(strings.ToLower(r.Host), ":")
		name, _ := s.domainOfHost(host)
		if httpAPI && isConnectionsPath(r.URL.Path) {
			connections.ServeHTTP(w, r)
			return
		}
		serve := func(w http.ResponseWriter, r *http.Request) { s.serveDomain(w, r, name) }
		if signed(r) {
			e.ServiceHTTP("execute-api", http.HandlerFunc(serve)).ServeHTTP(w, r)
			return
		}
		serve(w, r)
	}))
	if httpAPI {
		e.HandlePath(isConnectionsPath, connections)
	}
}

// InvokeURL is where a stage is served, in the host form.
func (s *Service) InvokeURL(apiID, region, stage string) string {
	host := apiID + ".execute-api." + region + ".localhost"
	if s.opts.Endpoint != nil {
		if u, err := url.Parse(s.opts.Endpoint()); err == nil && u.Port() != "" {
			host += ":" + u.Port()
		}
	}
	return "http://" + host + "/" + stage
}

// WebSocketURL is where a WebSocket API's stage accepts connections.
func (s *Service) WebSocketURL(apiID, region, stage string) string {
	return "ws" + strings.TrimPrefix(s.InvokeURL(apiID, region, stage), "http")
}

// snapshot is a deployment, ready to serve from.
type snapshot struct {
	api    doc
	routes *routeNode
}

func (s *Service) compileKey(account, region, apiID, deployment string) string {
	return account + "/" + region + "/" + apiID + "/" + deployment
}

func (s *Service) snapshotFor(st store, loc location, apiID, deploymentID string) (*snapshot, error) {
	key := s.compileKey(loc.account, loc.region, apiID, deploymentID)
	if v, ok := s.compile.Load(key); ok {
		return v.(*snapshot), nil
	}
	d, err := st.get("deployment", apiID, deploymentID)
	if err != nil {
		return nil, err
	}
	api := obj(d, "_snapshot")
	var refs []resourceRef
	for _, r := range resources(api) {
		r := r.(map[string]any)
		refs = append(refs, resourceRef{str(r, "id"), str(r, "path")})
	}
	snap := &snapshot{api: api, routes: buildRoutes(refs)}
	s.compile.Store(key, snap)
	return snap, nil
}

// statusWriter records what was sent, for the access log.
type statusWriter struct {
	http.ResponseWriter
	status, bytes int
	// capture, when set, also keeps the body, for the response cache.
	capture *bytes.Buffer
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	w.bytes += len(b)
	if w.capture != nil {
		w.capture.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// invocation is one request to a deployed stage.
type invocation struct {
	s         *Service
	w         *statusWriter
	r         *http.Request
	loc       location
	st        store
	apiID     string
	stageName string
	stage     doc
	snap      *snapshot
	started   time.Time
	requestID string

	deployment string // the deployment serving this request: the stage's, or its canary's
	canary     bool
	vpce       string // the VPC endpoint the request names

	path       string // the request path after the stage: /pets/1
	resource   resourceRef
	pathParams map[string]string
	method     doc
	httpMethod string
	body       []byte
	stageVars  map[string]string

	authorizer  doc // the authorizer's context, and principalId
	claims      doc
	identity    doc
	usageKey    string // the usageIdentifierKey an authorizer returned
	errorType   string
	errorMsg    string
	integStatus int
	integTime   time.Duration
	logLines    []string
}

func (s *Service) serveStage(rw http.ResponseWriter, r *http.Request) {
	if !s.begin() {
		writeMessage(rw, 503, "Service Unavailable")
		return
	}
	defer s.active.Done()
	w := &statusWriter{ResponseWriter: rw}

	ep, stageName, path, ok := parseInvoke(r)
	if !ok {
		writeMessage(w, 403, "Missing Authentication Token")
		return
	}
	apiID, region := ep.APIID, ep.Region
	loc, found, err := s.find(apiID)
	if err != nil {
		log.Printf("apigateway: look up %s: %v", apiID, err)
		writeMessage(w, 500, "Internal server error")
		return
	}
	if !found || region != "" && region != loc.region {
		writeMessage(w, 403, "Forbidden")
		return
	}
	db, err := s.dbs.For(loc.account)
	if err != nil {
		log.Printf("apigateway: open account %s: %v", loc.account, err)
		writeMessage(w, 500, "Internal server error")
		return
	}
	inv := &invocation{s: s, w: w, r: r, loc: loc, st: store{db, loc.region}, apiID: apiID, stageName: stageName,
		path: path, started: s.now(), requestID: protocol.RequestID(), httpMethod: r.Method}
	inv.stage, err = inv.st.get("stage", apiID, stageName)
	if err == errMissing {
		writeMessage(w, 403, "Missing Authentication Token")
		return
	}
	if err == nil {
		inv.deployment = str(inv.stage, "deploymentId")
		if canary := obj(inv.stage, "canarySettings"); str(canary, "deploymentId") != "" && canaryPick(num(canary, "percentTraffic"), s.roll()) {
			inv.deployment, inv.canary = str(canary, "deploymentId"), true
		}
		inv.snap, err = s.snapshotFor(inv.st, loc, apiID, inv.deployment)
	}
	if err != nil {
		log.Printf("apigateway: load stage %s/%s: %v", apiID, stageName, err)
		writeMessage(w, 500, "Internal server error")
		return
	}
	if !inv.checkEndpoint(ep) {
		return
	}
	defer inv.finish()
	inv.serve()
}

// parseInvoke reads the API, stage and path out of a request in any of the
// forms: a custom domain's mapping, the three execute-api URL forms. The
// endpoint's region is only known from the host form.
func parseInvoke(r *http.Request) (ep gateway.Endpoint, stage, path string, ok bool) {
	if t := infoOf(r).target; t != nil {
		return gateway.Endpoint{APIID: t.apiID}, t.stage, t.path, true
	}
	p := r.URL.Path
	if ep, found := gateway.ExecuteAPIRequest(r.Host, p, r.Header); found {
		stage, rest, _ := strings.Cut(strings.TrimPrefix(ep.Remainder, "/"), "/")
		return ep, stage, "/" + rest, stage != ""
	}
	if m := userPath.FindStringSubmatch(p); m != nil {
		rest := m[3]
		if rest == "" {
			rest = "/"
		}
		return gateway.Endpoint{APIID: m[1]}, m[2], rest, true
	}
	return gateway.Endpoint{}, "", "", false
}

func writeMessage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(doc{"message": message})
}

func (inv *invocation) serve() {
	r := inv.r
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequest+1))
	if err != nil || len(body) > maxRequest {
		inv.fail("REQUEST_TOO_LARGE", "Request Too Long")
		return
	}
	inv.body = body
	inv.stageVars = strMap(inv.stage, "variables")
	if inv.canary {
		maps.Copy(inv.stageVars, strMap(obj(inv.stage, "canarySettings"), "stageVariableOverrides"))
	}
	inv.identity = doc{"sourceIp": clientIP(r), "userAgent": r.UserAgent()}

	path := inv.path
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	ref, params, ok := inv.snap.routes.match(path)
	if !ok {
		inv.fail("MISSING_AUTHENTICATION_TOKEN", "")
		return
	}
	inv.resource, inv.pathParams = ref, params
	methods := obj(obj(resources(inv.snap.api), ref.ID), "resourceMethods")
	inv.method = obj(methods, r.Method)
	if inv.method == nil {
		inv.method = obj(methods, "ANY")
	}
	if inv.method == nil {
		inv.fail("MISSING_AUTHENTICATION_TOKEN", "")
		return
	}
	if !inv.authorize() || !inv.checkKey() || !inv.throttle() || !inv.validate() {
		return
	}
	inv.integrateCached()
}

func clientIP(r *http.Request) string {
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return ip
	}
	return r.RemoteAddr
}

// ---- gateway responses ----

var defaultMessages = map[string]string{
	"ACCESS_DENIED":                  "User is not authorized to access this resource with an explicit deny",
	"API_CONFIGURATION_ERROR":        "Internal server error",
	"AUTHORIZER_CONFIGURATION_ERROR": "Internal server error",
	"AUTHORIZER_FAILURE":             "Internal server error",
	"BAD_REQUEST_BODY":               "Invalid request body",
	"BAD_REQUEST_PARAMETERS":         "Missing required request parameters",
	"EXPIRED_TOKEN":                  "The security token included in the request is expired",
	"INTEGRATION_FAILURE":            "Network error communicating with endpoint",
	"INTEGRATION_TIMEOUT":            "Network error communicating with endpoint",
	"INVALID_API_KEY":                "Forbidden",
	"INVALID_SIGNATURE":              "The request signature we calculated does not match the signature you provided",
	"MISSING_AUTHENTICATION_TOKEN":   "Missing Authentication Token",
	"QUOTA_EXCEEDED":                 "Limit Exceeded",
	"REQUEST_TOO_LARGE":              "Request Too Long",
	"RESOURCE_NOT_FOUND":             "Not Found",
	"THROTTLED":                      "Too Many Requests",
	"UNAUTHORIZED":                   "Unauthorized",
	"UNSUPPORTED_MEDIA_TYPE":         "Unsupported Media Type",
	"WAF_FILTERED":                   "Forbidden",
}

var errorTypes = map[string]string{
	"ACCESS_DENIED": "AccessDeniedException", "UNAUTHORIZED": "UnauthorizedException", "INVALID_API_KEY": "ForbiddenException",
	"MISSING_AUTHENTICATION_TOKEN": "MissingAuthenticationTokenException", "THROTTLED": "TooManyRequestsException",
	"QUOTA_EXCEEDED": "LimitExceededException", "BAD_REQUEST_BODY": "BadRequestException", "BAD_REQUEST_PARAMETERS": "BadRequestException",
	"UNSUPPORTED_MEDIA_TYPE": "UnsupportedMediaTypeException", "REQUEST_TOO_LARGE": "RequestTooLargeException",
	"API_CONFIGURATION_ERROR": "InternalServerErrorException", "AUTHORIZER_CONFIGURATION_ERROR": "InternalServerErrorException",
	"AUTHORIZER_FAILURE": "InternalServerErrorException", "INTEGRATION_FAILURE": "BadGatewayException", "INTEGRATION_TIMEOUT": "GatewayTimeoutException",
}

// fail answers with the gateway response of a type: the API's own, or the
// default. message is what $context.error.messageString holds; empty takes
// the type's usual message.
func (inv *invocation) fail(typ, message string) {
	if message == "" {
		message = defaultMessages[typ]
	}
	inv.errorType, inv.errorMsg = typ, message
	custom := obj(obj(inv.snap.api, "_gwresponses"), typ)
	status := gatewayResponseDefaults[typ]
	if status == 0 {
		status = 500
	}
	if custom == nil {
		// DEFAULT_4XX and DEFAULT_5XX stand in for any type of their class.
		class := "DEFAULT_5XX"
		if status < 500 {
			class = "DEFAULT_4XX"
		}
		custom = obj(obj(inv.snap.api, "_gwresponses"), class)
	}
	headers := http.Header{}
	body := ""
	if custom != nil {
		if code, err := strconv.Atoi(str(custom, "statusCode")); err == nil {
			status = code
		}
		for name, v := range obj(custom, "responseParameters") {
			if h, ok := strings.CutPrefix(name, "gatewayresponse.header."); ok {
				headers.Set(h, inv.evalMapping(fmt.Sprint(v), nil))
			}
		}
		if tmpl := str(obj(custom, "responseTemplates"), "application/json"); tmpl != "" {
			out, err := inv.render(tmpl, "", map[string]any{"messageString": strconv.Quote(message), "message": message, "responseType": typ})
			if err != nil {
				inv.templateFailure(err)
				return
			}
			body = out
		}
	}
	if body == "" && (custom == nil || obj(custom, "responseTemplates") == nil) {
		data, _ := json.Marshal(doc{"message": message})
		body = string(data)
	}
	h := inv.w.Header()
	for k, v := range headers {
		h[k] = v
	}
	h.Set("Content-Type", "application/json")
	if t := errorTypes[typ]; t != "" {
		h.Set("X-Amzn-Errortype", t)
	}
	h.Set("X-Amzn-Requestid", inv.requestID)
	inv.w.WriteHeader(status)
	io.WriteString(inv.w, body)
}

// templateFailure answers a request whose mapping template aws-local can't
// run, with the reason, and logs it.
func (inv *invocation) templateFailure(err error) {
	log.Printf("apigateway: %s %s on %s/%s: %v", inv.httpMethod, inv.path, inv.apiID, inv.stageName, err)
	inv.errorType, inv.errorMsg = "API_CONFIGURATION_ERROR", err.Error()
	inv.w.Header().Set("Content-Type", "application/json")
	inv.w.Header().Set("X-Amzn-Requestid", inv.requestID)
	inv.w.WriteHeader(500)
	json.NewEncoder(inv.w).Encode(doc{"message": "aws-local can't run this mapping template: " + err.Error()})
}

// ---- request values ----

func (inv *invocation) queryValues() url.Values { return inv.r.URL.Query() }

// resourceMethods names what a path-and-method pair is in the method
// request's terms: method.request.path.X, .querystring.X, .header.X.
func (inv *invocation) methodRequestValue(expr string) (string, bool) {
	switch {
	case strings.HasPrefix(expr, "method.request.path."):
		v, ok := inv.pathParams[strings.TrimPrefix(expr, "method.request.path.")]
		return v, ok
	case strings.HasPrefix(expr, "method.request.querystring."):
		vals, ok := inv.queryValues()[strings.TrimPrefix(expr, "method.request.querystring.")]
		if !ok || len(vals) == 0 {
			return "", false
		}
		return vals[len(vals)-1], true
	case strings.HasPrefix(expr, "method.request.multivaluequerystring."):
		vals, ok := inv.queryValues()[strings.TrimPrefix(expr, "method.request.multivaluequerystring.")]
		return strings.Join(vals, ","), ok
	case strings.HasPrefix(expr, "method.request.header."):
		vals, ok := inv.r.Header[http.CanonicalHeaderKey(strings.TrimPrefix(expr, "method.request.header."))]
		if !ok || len(vals) == 0 {
			return "", false
		}
		return vals[0], true
	case strings.HasPrefix(expr, "method.request.multivalueheader."):
		vals, ok := inv.r.Header[http.CanonicalHeaderKey(strings.TrimPrefix(expr, "method.request.multivalueheader."))]
		return strings.Join(vals, ","), ok
	case expr == "method.request.body":
		return string(inv.body), true
	case strings.HasPrefix(expr, "method.request.body."):
		var root any
		if json.Unmarshal(inv.body, &root) != nil {
			return "", false
		}
		v, found := walkJSON(root, strings.Split(strings.TrimPrefix(expr, "method.request.body."), "."))
		return fmtJSON(v), found
	case strings.HasPrefix(expr, "stageVariables."):
		v, ok := inv.stageVars[strings.TrimPrefix(expr, "stageVariables.")]
		return v, ok
	case strings.HasPrefix(expr, "context."):
		return inv.contextValue(strings.TrimPrefix(expr, "context."))
	}
	return "", false
}

func walkJSON(v any, path []string) (any, bool) {
	for _, p := range path {
		switch c := v.(type) {
		case map[string]any:
			next, ok := c[p]
			if !ok {
				return nil, false
			}
			v = next
		case []any:
			i, err := strconv.Atoi(strings.Trim(p, "[]"))
			if err != nil || i < 0 || i >= len(c) {
				return nil, false
			}
			v = c[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func fmtJSON(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case nil:
		return ""
	}
	data, _ := json.Marshal(v)
	return string(data)
}

// evalMapping evaluates one value of a request or response parameter
// mapping: 'a literal', method.request.header.X, stageVariables.v,
// context.x and, for responses, integration.response.* through extra.
func (inv *invocation) evalMapping(expr string, extra func(string) (string, bool)) string {
	expr = strings.TrimSpace(expr)
	if len(expr) >= 2 && expr[0] == '\'' && expr[len(expr)-1] == '\'' {
		return expr[1 : len(expr)-1]
	}
	if extra != nil {
		if v, ok := extra(expr); ok {
			return v
		}
	}
	v, _ := inv.methodRequestValue(expr)
	return v
}

// contextValue reads $context.a.b for mappings and the access log.
func (inv *invocation) contextValue(path string) (string, bool) {
	v, found := walkJSON(map[string]any(inv.contextMap()), strings.Split(path, "."))
	return fmtJSON(v), found
}

// contextMap is $context.
func (inv *invocation) contextMap() doc {
	now := inv.s.now()
	identity := clone(inv.identity)
	authorizer := doc{}
	for k, v := range inv.authorizer {
		authorizer[k] = v
	}
	if inv.claims != nil {
		authorizer["claims"] = inv.claims
	}
	c := doc{
		"accountId": inv.loc.account, "apiId": inv.apiID, "stage": inv.stageName, "requestId": inv.requestID,
		"extendedRequestId": inv.requestID, "resourceId": inv.resource.ID, "resourcePath": inv.resource.Path,
		"path": "/" + inv.stageName + inv.path, "httpMethod": inv.httpMethod, "protocol": "HTTP/1.1", "domainName": inv.domainName(),
		"domainPrefix": inv.domainPrefix(), "requestTime": now.Format("02/Jan/2006:15:04:05 -0700"), "requestTimeEpoch": float64(now.UnixMilli()),
		"identity": identity, "authorizer": authorizer, "status": float64(inv.w.status),
		"responseLength": float64(inv.w.bytes), "responseLatency": float64(now.Sub(inv.started).Milliseconds()),
		"integrationLatency": float64(inv.integTime.Milliseconds()), "integrationStatus": float64(inv.integStatus),
		"error":        doc{"message": inv.errorMsg, "messageString": strconv.Quote(inv.errorMsg), "responseType": inv.errorType},
		"deploymentId": inv.deployment,
	}
	if inv.errorType == "" {
		c["error"] = doc{"message": "", "messageString": `""`, "responseType": ""}
	}
	return c
}

func mediaType(v string) string {
	mt, _, err := mime.ParseMediaType(v)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(strings.Split(v, ";")[0]))
	}
	return mt
}

// isBinary reports whether a media type is one of the API's binaryMediaTypes.
func (inv *invocation) isBinary(contentType string) bool {
	mt := mediaType(contentType)
	for _, b := range strList(inv.snap.api, "binaryMediaTypes") {
		b = strings.ReplaceAll(b, "~1", "/")
		if b == "*/*" || strings.EqualFold(b, mt) {
			return true
		}
		if strings.HasSuffix(b, "/*") && strings.HasPrefix(mt, strings.TrimSuffix(b, "*")) {
			return true
		}
	}
	return false
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func bytesOf(s string) []byte { return bytes.Clone([]byte(s)) }

var _ = awslocal.DefaultAccount

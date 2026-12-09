package apigateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/vtl"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// WebSocket APIs (apigatewayv2 with protocolType WEBSOCKET). A client
// connects to the stage's endpoint; $connect decides whether to accept, each
// message goes to the route its body selects, and $disconnect runs when the
// connection ends. The @connections API posts to, reads and closes
// connections. Clocks are the service's: a connection idle for ten minutes
// or open for two hours is closed on the next Tick.
//
// aws-local assembles a message before it checks the 128 KB limit: it can't
// tell 32 KB frames from the message they make up. A connection keeps the
// deployment it connected with.

const (
	wsIdleTimeout    = 10 * time.Minute
	wsMaxDuration    = 2 * time.Hour
	wsMaxMessage     = 128 << 10
	wsAuthorizerType = "REQUEST"
)

type wsTarget struct {
	loc              location
	api              doc
	apiID, stageName string
	stage, snapshot  doc
}

type wsConn struct {
	id, apiID, stage string
	loc              location
	domain           string
	conn             *websocket.Conn
	writeMu          sync.Mutex
	connectedAt      time.Time
	identity         doc
	headers          http.Header
	query            url.Values
	authorizer       doc
	stageVars        map[string]string
	snapshot         doc
	req              *http.Request

	mu          sync.Mutex
	lastActive  time.Time
	closeCode   int
	closeReason string
}

func (c *wsConn) touch(now time.Time) {
	c.mu.Lock()
	c.lastActive = now
	c.mu.Unlock()
}

func (c *wsConn) active() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastActive
}

// close sends a close frame and drops the connection; its read loop then
// ends and runs $disconnect with this code.
func (c *wsConn) close(code int, reason string) {
	c.mu.Lock()
	if c.closeCode == 0 {
		c.closeCode, c.closeReason = code, reason
	}
	c.mu.Unlock()
	c.writeMu.Lock()
	c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	c.writeMu.Unlock()
	c.conn.Close()
}

func (c *wsConn) send(kind int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.conn.WriteMessage(kind, data)
}

type wsHub struct {
	mu    sync.Mutex
	conns map[string]*wsConn
}

func (h *wsHub) add(c *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns == nil {
		h.conns = map[string]*wsConn{}
	}
	h.conns[c.id] = c
}

func (h *wsHub) remove(id string) {
	h.mu.Lock()
	delete(h.conns, id)
	h.mu.Unlock()
}

func (h *wsHub) get(id string) *wsConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[id]
}

func (h *wsHub) all() []*wsConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*wsConn, 0, len(h.conns))
	for _, c := range h.conns {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (h *wsHub) closeAll(code int, reason string) {
	for _, c := range h.all() {
		c.close(code, reason)
	}
}

// expire closes the connections that are idle or have been open too long.
func (h *wsHub) expire(now time.Time) {
	for _, c := range h.all() {
		switch {
		case now.Sub(c.connectedAt) >= wsMaxDuration:
			c.close(1001, "Maximum connection duration reached")
		case now.Sub(c.active()) >= wsIdleTimeout:
			c.close(1001, "Idle connection timeout")
		}
	}
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// wsRoute finds a route of the deployment by its key.
func wsRoute(snapshot doc, key string) doc {
	routes := obj(snapshot, "_routes")
	for _, id := range sortedKeys(routes) {
		if r := obj(routes, id); str(r, "routeKey") == key {
			return r
		}
	}
	return nil
}

func (s *Service) wsConnectionID() (string, error) {
	id, err := randomString(s.opts.Random, keyAlphabet, 15)
	return id + "=", err
}

func (t wsTarget) domain(r *http.Request) string {
	if d := infoOf(r).domain; d != "" {
		return d
	}
	host, _, _ := strings.Cut(strings.ToLower(r.Host), ":")
	return host
}

func (s *Service) serveWebSocket(w http.ResponseWriter, r *http.Request, t wsTarget) {
	if !websocket.IsWebSocketUpgrade(r) {
		w.Header().Set("Upgrade", "websocket")
		writeMessage(w, 426, "Upgrade Required")
		return
	}
	id, err := s.wsConnectionID()
	if err != nil {
		writeMessage(w, 500, "Internal server error")
		return
	}
	now := s.now()
	c := &wsConn{id: id, apiID: t.apiID, stage: t.stageName, loc: t.loc, domain: t.domain(r), connectedAt: now, lastActive: now,
		identity: doc{"sourceIp": clientIP(r), "userAgent": r.UserAgent()}, headers: r.Header.Clone(), query: r.URL.Query(),
		stageVars: strMap(t.stage, "stageVariables"), snapshot: t.snapshot, req: r.Clone(context.WithoutCancel(r.Context()))}
	if route := wsRoute(t.snapshot, "$connect"); route != nil {
		if status := s.wsConnect(c, t, route); status != 0 {
			writeMessage(w, status, http.StatusText(status))
			return
		}
	}
	conn, err := upgrader.Upgrade(w, r, http.Header{"X-Amzn-Requestid": {protocol.RequestID()}})
	if err != nil {
		return // Upgrade has answered
	}
	c.conn = conn
	conn.SetReadLimit(wsMaxMessage)
	conn.SetPingHandler(func(data string) error {
		c.touch(s.now())
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})
	conn.SetPongHandler(func(string) error { c.touch(s.now()); return nil })
	s.ws.add(c)
	defer s.ws.remove(c.id)
	defer conn.Close()
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			s.wsDisconnect(c, t, err)
			return
		}
		c.touch(s.now())
		body, binary := string(data), kind == websocket.BinaryMessage
		if binary {
			body = base64.StdEncoding.EncodeToString(data)
		}
		s.wsMessage(c, t, body, binary)
	}
}

// ---- events ----

func (c *wsConn) context(s *Service, eventType, routeKey string) doc {
	now := s.now()
	rc := doc{"routeKey": routeKey, "eventType": eventType, "extendedRequestId": protocol.RequestID(),
		"requestTime": now.Format("02/Jan/2006:15:04:05 -0700"), "messageDirection": "IN", "stage": c.stage,
		"connectedAt": c.connectedAt.UnixMilli(), "requestTimeEpoch": now.UnixMilli(), "identity": c.identity,
		"requestId": protocol.RequestID(), "domainName": c.domain, "connectionId": c.id, "apiId": c.apiID}
	if len(c.authorizer) > 0 {
		rc["authorizer"] = c.authorizer
	}
	return rc
}

func (c *wsConn) connectEvent(s *Service) doc {
	single, multi := httpEventValues(c.headers, false)
	event := doc{"headers": single, "multiValueHeaders": multi, "requestContext": c.context(s, "CONNECT", "$connect"), "isBase64Encoded": false}
	if len(c.query) > 0 {
		q, mq := httpEventValues(c.query, false)
		event["queryStringParameters"], event["multiValueQueryStringParameters"] = q, mq
	}
	return event
}

// ---- $connect ----

// wsConnect runs the authorizer and the $connect integration. It returns the
// status to refuse the connection with, or 0 to accept it.
func (s *Service) wsConnect(c *wsConn, t wsTarget, route doc) int {
	switch str(route, "authorizationType") {
	case "AWS_IAM":
		if _, ok := protocol.SigningScope(c.req); !ok {
			return 403
		}
	case "CUSTOM":
		if status := s.wsAuthorize(c, t, route); status != 0 {
			return status
		}
	}
	if str(route, "target") == "" {
		return 0
	}
	event := c.connectEvent(s)
	out, status, err := s.wsIntegrate(c, t, route, event, "")
	if err != nil {
		log.Printf("apigateway: $connect on %s/%s: %v", c.apiID, c.stage, err)
		return 500
	}
	if status >= 300 {
		return status
	}
	_ = out
	return 0
}

// wsAuthorize runs a REQUEST authorizer for $connect. Results aren't cached.
func (s *Service) wsAuthorize(c *wsConn, t wsTarget, route doc) int {
	auth := obj(obj(t.snapshot, "_authorizers"), str(route, "authorizerId"))
	if auth == nil || str(auth, "authorizerType") != wsAuthorizerType {
		return 500
	}
	for _, source := range strList(auth, "identitySource") {
		var value string
		switch {
		case strings.HasPrefix(source, "route.request.header."):
			value = c.headers.Get(strings.TrimPrefix(source, "route.request.header."))
		case strings.HasPrefix(source, "route.request.querystring."):
			value = c.query.Get(strings.TrimPrefix(source, "route.request.querystring."))
		}
		if value == "" {
			return 401
		}
	}
	arn := fmt.Sprintf("arn:aws:execute-api:%s:%s:%s/%s/$connect", c.loc.region, c.loc.account, c.apiID, c.stage)
	event := c.connectEvent(s)
	event["type"], event["methodArn"] = "REQUEST", arn
	event["stageVariables"] = c.stageVars
	delete(event, "isBase64Encoded")
	payload, _ := json.Marshal(event)
	fn := s.lambda()
	if fn == nil {
		return 500
	}
	out, fnErr, err := fn.Invoke(context.Background(), httpLambdaARN(str(auth, "authorizerUri")), payload)
	if err != nil {
		return 500
	}
	var response doc
	if json.Unmarshal(out, &response) != nil {
		return 500
	}
	if fnErr != "" {
		if str(response, "errorMessage") == "Unauthorized" {
			return 401
		}
		return 500
	}
	if response["policyDocument"] == nil || str(response, "principalId") == "" {
		return 500
	}
	if evaluatePolicy(response["policyDocument"], arn) != verdictAllow {
		return 403
	}
	c.authorizer = clone(obj(response, "context"))
	c.authorizer["principalId"] = str(response, "principalId")
	return 0
}

// ---- messages ----

func (s *Service) wsMessage(c *wsConn, t wsTarget, body string, binary bool) {
	route := selectWSRoute(obj(c.snapshot, "_routes"), str(c.snapshot, "routeSelectionExpression"), []byte(body))
	if route == nil || str(route, "target") == "" {
		c.send(websocket.TextMessage, []byte(fmt.Sprintf(`{"message":"Forbidden","connectionId":%q,"requestId":%q}`, c.id, protocol.RequestID())))
		return
	}
	rc := c.context(s, "MESSAGE", str(route, "routeKey"))
	rc["messageId"] = c.id[:len(c.id)-1] + "A="
	event := doc{"requestContext": rc, "body": body, "isBase64Encoded": binary}
	out, status, err := s.wsIntegrate(c, t, route, event, body)
	if err != nil || status >= 500 {
		if err != nil {
			log.Printf("apigateway: %s on %s/%s: %v", str(route, "routeKey"), c.apiID, c.stage, err)
		}
		c.send(websocket.TextMessage, []byte(fmt.Sprintf(`{"message":"Internal server error","connectionId":%q,"requestId":%q}`, c.id, protocol.RequestID())))
		return
	}
	if str(route, "routeResponseSelectionExpression") == "" || len(obj(route, "_routeresponses")) == 0 {
		return
	}
	c.touch(s.now())
	if err := c.send(websocket.TextMessage, out); err != nil {
		log.Printf("apigateway: reply to %s: %v", c.id, err)
	}
}

func (s *Service) wsDisconnect(c *wsConn, t wsTarget, readErr error) {
	c.mu.Lock()
	code, reason := c.closeCode, c.closeReason
	c.mu.Unlock()
	if ce, ok := readErr.(*websocket.CloseError); ok && code == 0 {
		code, reason = ce.Code, ce.Text
	}
	if code == 0 {
		code = 1006
	}
	route := wsRoute(c.snapshot, "$disconnect")
	if route == nil || str(route, "target") == "" {
		return
	}
	single, multi := httpEventValues(c.headers, false)
	rc := c.context(s, "DISCONNECT", "$disconnect")
	rc["disconnectStatusCode"], rc["disconnectReason"] = code, reason
	event := doc{"headers": single, "multiValueHeaders": multi, "requestContext": rc, "isBase64Encoded": false}
	if _, _, err := s.wsIntegrate(c, t, route, event, ""); err != nil {
		log.Printf("apigateway: $disconnect on %s/%s: %v", c.apiID, c.stage, err)
	}
}

// ---- integrations ----

// wsIntegrate runs a route's integration and returns what it answered: for a
// Lambda proxy the function's response, for the others the response body
// after the integration response's template. status is the HTTP status of an
// HTTP integration, or the statusCode of a Lambda proxy's answer; 200 when
// there is none.
func (s *Service) wsIntegrate(c *wsConn, t wsTarget, route, event doc, body string) (out []byte, status int, err error) {
	integration := obj(obj(t.snapshot, "_integrations"), strings.TrimPrefix(str(route, "target"), "integrations/"))
	if integration == nil {
		return nil, 0, fmt.Errorf("the route %s has no integration", str(route, "routeKey"))
	}
	inv := &invocation{s: s, r: c.req, w: &statusWriter{}, loc: c.loc, apiID: c.apiID, stageName: c.stage, stageVars: c.stageVars,
		pathParams: map[string]string{}, identity: c.identity, started: s.now(), requestID: protocol.RequestID(), httpMethod: "POST"}
	uri := inv.expandVars(str(integration, "integrationUri"))
	switch typ := str(integration, "integrationType"); typ {
	case "AWS_PROXY":
		arn := httpLambdaARN(uri)
		fn := s.lambda()
		if arn == "" || fn == nil {
			return nil, 0, fmt.Errorf("a proxy integration needs a Lambda function and Lambda running, and has %q", uri)
		}
		payload, _ := json.Marshal(event)
		res, fnErr, err := fn.Invoke(c.req.Context(), arn, payload)
		if err != nil {
			return nil, 0, err
		}
		if fnErr != "" {
			return nil, 500, fmt.Errorf("%s failed (%s): %s", arn, fnErr, res)
		}
		return lambdaMessage(res), proxyStatus(res), nil
	case "MOCK", "AWS", "HTTP", "HTTP_PROXY":
		return s.wsCustom(inv, integration, typ, uri, body, event)
	}
	return nil, 0, fmt.Errorf("the integration type %q isn't served", str(integration, "integrationType"))
}

// lambdaMessage is what a proxy function's answer sends to the client: a JSON
// string as its text, anything else as it is.
func lambdaMessage(out []byte) []byte {
	var text string
	if json.Unmarshal(out, &text) == nil {
		return []byte(text)
	}
	return out
}

// proxyStatus is the statusCode of a function's answer, which $connect uses to
// accept or refuse; 200 when the answer has none.
func proxyStatus(out []byte) int {
	var r struct{ StatusCode int }
	if json.Unmarshal(out, &r) == nil && r.StatusCode != 0 {
		return r.StatusCode
	}
	return 200
}

func (s *Service) wsCustom(inv *invocation, i doc, typ, uri, body string, event doc) ([]byte, int, error) {
	templates := obj(i, "requestTemplates")
	selector := "$default"
	if expr := str(i, "templateSelectionExpression"); expr != "" {
		if key, ok := wsRouteKey(expr, []byte(body)); ok {
			selector = key
		}
	}
	text := body
	if body == "" {
		data, _ := json.Marshal(event)
		text = string(data)
	}
	if tmpl := str(templates, selector); tmpl != "" {
		var err error
		text, err = vtl.Render(tmpl, vtl.Env(vtl.Request{Body: body, Path: map[string]string{}, Query: map[string]string{}, Header: map[string]string{}},
			obj(event, "requestContext"), inv.stageVars))
		if err != nil {
			return nil, 0, err
		}
	} else if str(i, "passthroughBehavior") == "NEVER" || typ == "MOCK" {
		return nil, 0, fmt.Errorf("the integration has no request template for %q", selector)
	}
	method := str(i, "integrationMethod")
	if method == "" || method == "ANY" {
		method = "POST"
	}
	legacy := doc{"uri": uri, "httpMethod": method, "requestParameters": i["requestParameters"], "credentials": str(i, "credentialsArn"),
		"timeoutInMillis": i["timeoutInMillis"], "connectionType": str(i, "connectionType"), "connectionId": str(i, "connectionId")}
	var up *upstream
	switch typ {
	case "MOCK":
		var m doc
		if json.Unmarshal([]byte(text), &m) != nil || m["statusCode"] == nil {
			return nil, 0, fmt.Errorf("a MOCK integration's request template has to make {\"statusCode\": 200}, and made %q", text)
		}
		up = &upstream{status: int(num(m, "statusCode")), header: http.Header{}, body: []byte(text)}
	case "AWS":
		var err error
		if up, err = inv.callAWS(legacy, text); err != nil {
			return nil, 0, err
		}
	default:
		if !strings.HasPrefix(uri, "http://") && !strings.HasPrefix(uri, "https://") {
			return nil, 0, fmt.Errorf("the integration URI %q isn't an http or https URL", uri)
		}
		header, query, path := inv.integrationParams(legacy)
		rawURL, err := inv.httpURL(legacy, path, query, false)
		if err != nil {
			return nil, 0, err
		}
		if typ == "HTTP_PROXY" {
			text = body
		}
		if up, err = inv.callHTTP(legacy, method, rawURL, header, false, []byte(text)); err != nil {
			return nil, 0, err
		}
	}
	out := up.body
	if typ != "HTTP_PROXY" {
		for _, key := range sortedKeys(obj(i, "_integrationresponses")) {
			ir := obj(obj(i, "_integrationresponses"), key)
			if str(ir, "integrationResponseKey") != "$default" {
				continue
			}
			if tmpl := str(obj(ir, "responseTemplates"), "$default"); tmpl != "" {
				rendered, err := vtl.Render(tmpl, vtl.Env(vtl.Request{Body: string(up.body), Path: map[string]string{}, Query: map[string]string{}, Header: map[string]string{}},
					obj(event, "requestContext"), inv.stageVars))
				if err != nil {
					return nil, 0, err
				}
				out = []byte(rendered)
			}
		}
	}
	return out, up.status, nil
}

// ---- @connections ----

// isConnectionsPath says whether a path ends in /@connections/ID.
func isConnectionsPath(p string) bool {
	i := strings.LastIndex(p, "/@connections/")
	return i >= 0 && !strings.Contains(p[i+len("/@connections/"):], "/")
}

// serveConnections is the @connections API: POST sends the body to the
// connection, GET describes it and DELETE closes it. The call is signed as
// execute-api, and checked as execute-api:ManageConnections when IAM is on.
func (s *Service) serveConnections(w http.ResponseWriter, r *http.Request) {
	if !s.begin() {
		writeMessage(w, 503, "Service Unavailable")
		return
	}
	defer s.active.Done()
	p := r.URL.Path
	i := strings.LastIndex(p, "/@connections/")
	id, _ := url.PathUnescape(p[i+len("/@connections/"):])
	conn := s.ws.get(id)
	apiID, stage := "*", "*"
	if conn != nil {
		apiID, stage = conn.apiID, conn.stage
	}
	if err := protocol.Authorize(r.Context(), "ManageConnections", map[string]any{"ApiId": apiID, "Stage": stage, "Method": r.Method,
		"ApiSpecificResourcePath": "@connections/" + id}); err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
	if conn == nil {
		writeError(w, apiError(http.StatusGone, "GoneException", "The connection with the provided id no longer exists."))
		return
	}
	switch r.Method {
	case http.MethodPost:
		data, err := readLimited(r, wsMaxMessage)
		if err != nil {
			writeError(w, apiError(http.StatusRequestEntityTooLarge, "PayloadTooLargeException", "The message is larger than 128 KB."))
			return
		}
		kind := websocket.BinaryMessage
		if utf8.Valid(data) {
			kind = websocket.TextMessage
		}
		if err := conn.send(kind, data); err != nil {
			writeError(w, apiError(http.StatusGone, "GoneException", "The connection with the provided id no longer exists."))
			return
		}
		conn.touch(s.now())
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(doc{"connectedAt": conn.connectedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
			"identity": conn.identity, "lastActiveAt": conn.active().UTC().Format("2006-01-02T15:04:05.000Z")})
	case http.MethodDelete:
		conn.close(1000, "")
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, apiError(http.StatusMethodNotAllowed, "BadRequestException", "Use POST, GET or DELETE on a connection."))
	}
}

func readLimited(r *http.Request, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("body over %d bytes", limit)
	}
	return data, nil
}

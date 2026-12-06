package apigateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gcp-local/pkg/aws/apigateway/internal/gateway"
	"gcp-local/pkg/aws/lambda"
	"gcp-local/pkg/aws/protocol"
)

var httpPathVariable = regexp.MustCompile(`^\{([A-Za-z0-9_.-]+)(\+)?\}$`)

func validHTTPRouteKey(key string) bool {
	if key == "$default" {
		return true
	}
	method, path, ok := strings.Cut(key, " ")
	if !ok || !slices.Contains([]string{"ANY", "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"}, method) ||
		!strings.HasPrefix(path, "/") || strings.ContainsAny(path, " ?#") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	names := map[string]bool{}
	for i, part := range parts {
		if !strings.ContainsAny(part, "{}") {
			continue
		}
		m := httpPathVariable.FindStringSubmatch(part)
		if m == nil || names[m[1]] || (m[2] == "+" && i != len(parts)-1) {
			return false
		}
		names[m[1]] = true
	}
	return true
}

func selectHTTPRoute(routes doc, method, rawPath string) (doc, map[string]string) {
	path := strings.Split(strings.TrimPrefix(rawPath, "/"), "/")
	for i, part := range path {
		if decoded, err := url.PathUnescape(part); err == nil {
			path[i] = decoded
		}
	}
	var selected, fallback doc
	var params map[string]string
	var best []int
	for _, id := range sortedKeys(routes) {
		candidate := obj(routes, id)
		key := str(candidate, "routeKey")
		if key == "$default" {
			fallback = candidate
			continue
		}
		verb, pattern, _ := strings.Cut(key, " ")
		if verb != method && verb != "ANY" {
			continue
		}
		values, rank, ok := matchHTTPPath(pattern, path)
		if !ok {
			continue
		}
		rank = append(rank, 0)
		if verb == method {
			rank[len(rank)-1] = 1
		}
		if selected == nil || slices.Compare(rank, best) > 0 {
			selected, params, best = candidate, values, rank
		}
	}
	if selected == nil {
		return fallback, nil
	}
	return selected, params
}

func matchHTTPPath(pattern string, path []string) (map[string]string, []int, bool) {
	parts := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	params := map[string]string{}
	// Non-greedy routes outrank greedy routes. Within either group, prefer
	// literal segments at the first point where two matches differ.
	rank := []int{1}
	for i, part := range parts {
		if i >= len(path) {
			return nil, nil, false
		}
		if m := httpPathVariable.FindStringSubmatch(part); m != nil && path[i] != "" {
			if m[2] == "+" {
				params[m[1]] = strings.Join(path[i:], "/")
				rank[0] = 0
				return params, append(rank, 0), true
			}
			params[m[1]] = path[i]
			rank = append(rank, 1)
		} else if part == path[i] {
			rank = append(rank, 2)
		} else {
			return nil, nil, false
		}
	}
	return params, rank, len(parts) == len(path)
}

func (s *Service) serveHTTPAPI(w http.ResponseWriter, r *http.Request) bool {
	var id, region, rawPath, fixedStage string
	t := infoOf(r).target
	if t != nil {
		id, rawPath, fixedStage = t.apiID, t.path, t.stage
	} else {
		ep, ok := gateway.ExecuteAPIRequest(r.Host, r.URL.EscapedPath(), r.Header)
		if !ok {
			return false
		}
		id, region, rawPath = ep.APIID, ep.Region, ep.Remainder
	}
	if !s.begin() {
		writeMessage(w, 503, "Service Unavailable")
		return true
	}
	defer s.active.Done()
	loc, found, err := s.findKind(id, httpAPIKind, &s.httpLocations)
	if err != nil {
		writeMessage(w, 500, "Internal Server Error")
		return true
	}
	if !found {
		if t != nil {
			writeMessage(w, 404, "Not Found")
			return true
		}
		return false
	}
	st, err := s.store(protocol.Caller{Account: loc.account, Region: loc.region})
	if err != nil {
		writeMessage(w, 500, "Internal Server Error")
		return true
	}
	api, err := st.get(httpAPIKind, "", id)
	if err == errMissing {
		return false
	}
	if err != nil {
		writeMessage(w, 500, "Internal Server Error")
		return true
	}
	if t == nil && ((region != "" && region != loc.region) || boolean(api, "disableExecuteApiEndpoint")) {
		writeMessage(w, 403, "Forbidden")
		return true
	}
	var stageName string
	var stage doc
	if fixedStage != "" {
		stageName, stage = fixedStage, obj(obj(api, "_stages"), fixedStage)
	} else {
		stageName, stage, rawPath = selectHTTPStage(obj(api, "_stages"), rawPath)
	}
	snapshot := obj(obj(obj(api, "_deployments"), str(stage, "deploymentId")), "_snapshot")
	if snapshot == nil {
		writeMessage(w, 404, "Not Found")
		return true
	}
	if str(api, "protocolType") == "WEBSOCKET" {
		s.serveWebSocket(w, r, wsTarget{loc: loc, api: api, apiID: id, stageName: stageName, stage: stage, snapshot: snapshot})
		return true
	}
	route, params := selectHTTPRoute(obj(snapshot, "_routes"), r.Method, rawPath)
	path, _ := url.PathUnescape(rawPath)
	req := r.Clone(r.Context())
	req.URL.Path, req.URL.RawPath = path, rawPath
	inv := &httpInvocation{s: s, r: req, w: &statusWriter{ResponseWriter: w}, loc: loc, apiID: id, stageName: stageName,
		stage: stage, route: route, params: params, started: s.now(), requestID: protocol.RequestID(), deploymentID: str(stage, "deploymentId")}
	inv.w.Header().Set("X-Amzn-Requestid", inv.requestID)
	defer inv.writeAccess()
	inv.serve(snapshot)
	return true
}

func selectHTTPStage(stages doc, rawPath string) (string, doc, string) {
	first, remaining, _ := strings.Cut(strings.TrimPrefix(rawPath, "/"), "/")
	stageName, _ := url.PathUnescape(first)
	if stage := obj(stages, stageName); stage != nil && stageName != "$default" {
		return stageName, stage, "/" + remaining
	}
	return "$default", obj(stages, "$default"), rawPath
}

type httpInvocation struct {
	s                                         *Service
	r                                         *http.Request
	w                                         *statusWriter
	loc                                       location
	apiID, stageName, requestID, deploymentID string
	stage, route, authorizer                  doc
	params                                    map[string]string
	body                                      []byte
	started                                   time.Time
	integrationStatus                         int
	integrationLatency                        time.Duration
}

func (inv *httpInvocation) serve(snapshot doc) {
	cors := obj(snapshot, "corsConfiguration")
	preflight := inv.r.Method == "OPTIONS" && inv.r.Header.Get("Origin") != "" && inv.r.Header.Get("Access-Control-Request-Method") != ""
	if preflight && cors != nil && (inv.route == nil || str(inv.route, "routeKey") == "$default") {
		if inv.route != nil && str(inv.route, "authorizationType") != "NONE" {
			if status := inv.authorizeHTTP(snapshot); status != 0 {
				inv.fail(status)
				return
			}
		}
		applyHTTPCORS(inv.w.Header(), inv.r, cors, true)
		inv.w.WriteHeader(http.StatusNoContent)
		return
	}
	if !inv.admit() {
		inv.fail(429)
		return
	}
	if inv.route == nil {
		inv.fail(404)
		return
	}
	if status := inv.authorizeHTTP(snapshot); status != 0 {
		inv.fail(status)
		return
	}
	if preflight && cors != nil {
		applyHTTPCORS(inv.w.Header(), inv.r, cors, true)
		inv.w.WriteHeader(http.StatusNoContent)
		return
	}
	var err error
	inv.body, err = io.ReadAll(io.LimitReader(inv.r.Body, maxRequest+1))
	if err != nil {
		inv.fail(400)
		return
	}
	if len(inv.body) > maxRequest {
		inv.fail(413)
		return
	}
	integration := obj(obj(snapshot, "_integrations"), strings.TrimPrefix(str(inv.route, "target"), "integrations/"))
	if integration == nil {
		inv.fail(500)
		return
	}
	start := inv.s.now()
	ctx, complete := inv.s.httpTimeout(inv.r.Context(), integration)
	defer complete()
	type result struct {
		response *upstream
		err      error
	}
	results := make(chan result, 1)
	if !inv.s.begin() {
		inv.fail(503)
		return
	}
	// The integration owns its request. It may take time to return after
	// cancellation, so it never writes to the client response.
	backend := *inv
	backend.w = &statusWriter{status: inv.w.status, bytes: inv.w.bytes}
	backend.r = inv.r.Clone(ctx)
	go func() {
		defer inv.s.active.Done()
		up, err := backend.callIntegration(integration)
		results <- result{up, err}
	}()
	var up *upstream
	select {
	case res := <-results:
		up, err = res.response, res.err
	case <-ctx.Done():
		err = context.Cause(ctx)
	}
	inv.integrationLatency = inv.s.now().Sub(start)
	if context.Cause(ctx) == context.DeadlineExceeded || inv.integrationLatency >= httpIntegrationTimeout(integration) {
		writeMessage(inv.w, 504, "Endpoint request timed out")
		return
	}
	if err != nil {
		inv.fail(500)
		return
	}
	inv.integrationStatus = up.status
	inv.mapHTTPResponse(up, obj(obj(integration, "responseParameters"), strconv.Itoa(up.status)))
	applyHTTPCORS(up.header, inv.r, cors, false)
	for k, values := range up.header {
		if httpHopHeader(k) || strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "X-Amzn-Requestid") {
			continue
		}
		inv.w.Header()[k] = values
	}
	inv.w.WriteHeader(up.status)
	inv.w.Write(up.body)
}

func (inv *httpInvocation) fail(code int) {
	message := http.StatusText(code)
	if code == 413 {
		message = "Request Entity Too Large"
	}
	writeMessage(inv.w, code, message)
}

type httpDeadline struct {
	when   time.Time
	cancel context.CancelCauseFunc
}

func httpIntegrationTimeout(integration doc) time.Duration {
	ms := int(num(integration, "timeoutInMillis"))
	if ms == 0 {
		ms = 30000
	}
	return time.Duration(ms) * time.Millisecond
}

func (s *Service) httpTimeout(parent context.Context, integration doc) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	d := &httpDeadline{when: s.now().Add(httpIntegrationTimeout(integration)), cancel: cancel}
	s.closeMu.Lock()
	if s.closing {
		s.closeMu.Unlock()
		cancel(context.Canceled)
		return ctx, func() {}
	}
	s.deadlinesMu.Lock()
	if s.deadlines == nil {
		s.deadlines = make(map[*httpDeadline]struct{})
	}
	s.deadlines[d] = struct{}{}
	s.deadlinesMu.Unlock()
	s.closeMu.Unlock()
	return ctx, func() {
		s.deadlinesMu.Lock()
		delete(s.deadlines, d)
		s.deadlinesMu.Unlock()
		cancel(nil)
	}
}

// Tick cancels HTTP API integrations whose timeout has elapsed on the stack clock.
func (s *Service) Tick(context.Context) {
	now := s.now()
	s.httpAuth.expire(now)
	s.cache.expire(now)
	s.ws.expire(now)
	s.deadlinesMu.Lock()
	defer s.deadlinesMu.Unlock()
	for d := range s.deadlines {
		if !now.Before(d.when) {
			d.cancel(context.DeadlineExceeded)
			delete(s.deadlines, d)
		}
	}
}

func (inv *httpInvocation) callIntegration(integration doc) (*upstream, error) {
	if subtype := str(integration, "integrationSubtype"); subtype != "" {
		return inv.httpServiceIntegration(subtype, obj(integration, "requestParameters"))
	}
	if str(integration, "integrationType") == "HTTP_PROXY" {
		return inv.httpProxyIntegration(integration)
	}
	version := str(integration, "payloadFormatVersion")
	req := inv.mapHTTPRequest(obj(integration, "requestParameters"))
	target := httpLambdaARN(inv.expandHTTPStageVariables(str(integration, "integrationUri")))
	out, fnErr, err := inv.s.invokeHTTPFunction(req.Context(), target, inv.event(req, inv.body, version, inv.authorizer))
	if err != nil {
		return nil, err
	}
	if fnErr != "" {
		return nil, fmt.Errorf("Lambda integration returned a function error")
	}
	var status int
	var headers http.Header
	var body []byte
	if version == "1.0" {
		status, headers, body, err = httpResponseV1(out)
	} else {
		status, headers, body, err = lambda.MapHTTPResponse(out)
	}
	return &upstream{status: status, header: headers, body: body}, err
}

func (s *Service) invokeHTTPFunction(ctx context.Context, target string, payload []byte) ([]byte, string, error) {
	if fn := s.lambda(); fn != nil && target != "" {
		return fn.Invoke(ctx, target, payload)
	}
	return nil, "", fmt.Errorf("Lambda function unavailable")
}

func (inv *httpInvocation) event(r *http.Request, body []byte, version string, auth doc) []byte {
	meta := lambda.HTTPEventContext{RouteKey: str(inv.route, "routeKey"), Stage: inv.stageName, AccountID: inv.loc.account,
		DomainName: inv.domain(), DomainPrefix: inv.apiID, APIID: inv.apiID, RequestID: inv.requestID, Time: inv.started,
		PathParameters: inv.params, StageVariables: strMap(inv.stage, "stageVariables"), Authorizer: auth}
	event := lambda.BuildHTTPEvent(r, body, meta)
	if version != "1.0" {
		return event
	}
	var v2 doc
	_ = json.Unmarshal(event, &v2)
	_, routePath, _ := strings.Cut(meta.RouteKey, " ")
	if meta.RouteKey == "$default" {
		routePath = "$default"
	}
	context := obj(v2, "requestContext")
	identity := httpFields(obj(context, "http"), "sourceIp userAgent")
	delete(context, "http")
	delete(context, "time")
	delete(context, "timeEpoch")
	delete(context, "routeKey")
	context["identity"], context["httpMethod"], context["protocol"] = identity, r.Method, r.Proto
	context["resourcePath"], context["path"] = routePath, r.URL.Path
	context["requestTime"], context["requestTimeEpoch"] = inv.started.Format("02/Jan/2006:15:04:05 -0700"), inv.started.UnixMilli()
	if jwtContext := obj(auth, "jwt"); jwtContext != nil {
		context["authorizer"] = jwtContext
	} else if lambdaContext := obj(auth, "lambda"); lambdaContext != nil {
		context["authorizer"] = lambdaContext
	}
	out := httpFields(v2, "body isBase64Encoded pathParameters stageVariables requestContext")
	out["version"], out["resource"], out["path"], out["httpMethod"] = "1.0", routePath, r.URL.Path, r.Method
	headers := r.Header.Clone()
	headers.Set("Host", r.Host)
	out["headers"], out["multiValueHeaders"] = httpEventValues(headers, true)
	out["queryStringParameters"], out["multiValueQueryStringParameters"] = httpEventValues(r.URL.Query(), false)
	if _, ok := out["body"]; !ok {
		out["body"] = nil
	}
	data, _ := json.Marshal(out)
	return data
}

func httpEventValues(values map[string][]string, fold bool) (map[string]string, map[string][]string) {
	single, multi := map[string]string{}, map[string][]string{}
	for key, vals := range values {
		if fold {
			key = strings.ToLower(key)
		}
		if len(vals) > 0 {
			single[key] = vals[len(vals)-1]
			multi[key] = vals
		}
	}
	return single, multi
}

func httpResponseV1(payload []byte) (int, http.Header, []byte, error) {
	var response struct {
		StatusCode int                 `json:"statusCode"`
		Headers    map[string]string   `json:"headers"`
		Multi      map[string][]string `json:"multiValueHeaders"`
		Body       string              `json:"body"`
		Base64     bool                `json:"isBase64Encoded"`
	}
	if err := json.Unmarshal(payload, &response); err != nil {
		return 0, nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 599 {
		return 0, nil, nil, fmt.Errorf("invalid Lambda response status code %d", response.StatusCode)
	}
	headers := http.Header{}
	for k, v := range response.Headers {
		headers.Set(k, v)
	}
	for k, v := range response.Multi {
		headers[http.CanonicalHeaderKey(k)] = v
	}
	body := []byte(response.Body)
	var err error
	if response.Base64 {
		body, err = b64decode(response.Body)
	}
	return response.StatusCode, headers, body, err
}

func (inv *httpInvocation) httpProxyIntegration(integration doc) (*upstream, error) {
	uri := inv.expandHTTPStageVariables(str(integration, "integrationUri"))
	if str(integration, "connectionType") == "VPC_LINK" {
		// There is no load balancer or Cloud Map behind a VPC link here: a
		// private integration is sent to its URI, if that is a URL on a
		// private network, which the client enforces.
		st, err := inv.s.store(protocol.Caller{Account: inv.loc.account, Region: inv.loc.region})
		if err != nil {
			return nil, err
		}
		id := inv.expandHTTPStageVariables(str(integration, "connectionId"))
		if _, err := st.get("httpvpclink", "", id); err != nil {
			return nil, fmt.Errorf("the integration uses the VPC link %q, which doesn't exist", id)
		}
		if !strings.HasPrefix(uri, "http://") && !strings.HasPrefix(uri, "https://") {
			return nil, fmt.Errorf("the private integration's URI %q is a load balancer or Cloud Map ARN, which aws-local can't resolve: use the address of the target as an http or https URL", uri)
		}
	}
	for name, value := range inv.params {
		escaped := url.PathEscape(value)
		greedy := strings.Join(escapeHTTPPathParts(value), "/")
		if strings.HasSuffix(str(inv.route, "routeKey"), "/{"+name+"+}") {
			escaped = greedy
		}
		uri = strings.ReplaceAll(uri, "{"+name+"}", escaped)
		uri = strings.ReplaceAll(uri, "{"+name+"+}", greedy)
	}
	target, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	input := inv.mapHTTPRequest(obj(integration, "requestParameters"))
	switch {
	case obj(integration, "requestParameters")["overwrite:path"] != nil:
		target.Path, target.RawPath = input.URL.Path, input.URL.RawPath
	case str(inv.route, "routeKey") == "$default":
		base := strings.TrimSuffix(target.EscapedPath(), "/")
		target.RawPath = base + input.URL.EscapedPath()
		target.Path, _ = url.PathUnescape(target.RawPath)
	}
	if target.RawQuery == "" {
		target.RawQuery = input.URL.RawQuery
	} else if input.URL.RawQuery != "" {
		target.RawQuery += "&" + input.URL.RawQuery
	}
	method := str(integration, "integrationMethod")
	if method == "" || method == "ANY" {
		method = input.Method
	}
	req, err := http.NewRequestWithContext(input.Context(), method, target.String(), bytes.NewReader(inv.body))
	if err != nil {
		return nil, err
	}
	for k, v := range input.Header {
		if !httpHopHeader(k) && !strings.EqualFold(k, "Content-Length") {
			req.Header[k] = v
		}
	}
	res, err := inv.s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxRequest+1))
	if err == nil && len(body) > maxRequest {
		err = fmt.Errorf("integration response exceeds payload limit")
	}
	return &upstream{status: res.StatusCode, header: res.Header, body: body}, err
}

func escapeHTTPPathParts(value string) []string {
	parts := strings.Split(value, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return parts
}

func httpHopHeader(key string) bool {
	switch http.CanonicalHeaderKey(key) {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

type httpServiceAction struct {
	service, target, version, operation string
}

var httpServiceActions = map[string]httpServiceAction{
	"SQS-SendMessage":              {"sqs", "AmazonSQS", "1.0", "SendMessage"},
	"EventBridge-PutEvents":        {"events", "AWSEvents", "1.1", "PutEvents"},
	"StepFunctions-StartExecution": {"states", "AWSStepFunctions", "1.0", "StartExecution"},
	"Kinesis-PutRecord":            {"kinesis", "Kinesis_20131202", "1.1", "PutRecord"},
}

func (inv *httpInvocation) httpServiceIntegration(subtype string, mappings doc) (*upstream, error) {
	action, ok := httpServiceActions[subtype]
	if !ok {
		return nil, fmt.Errorf("unsupported integration subtype %s", subtype)
	}
	if inv.s.opts.Edge == nil || inv.s.opts.Edge() == nil {
		return nil, fmt.Errorf("integration requires the aws-local edge")
	}
	body := doc{}
	for key := range mappings {
		body[key] = inv.httpExpression(str(mappings, key), nil)
	}
	region := inv.loc.region
	if v := str(body, "Region"); v != "" {
		region = v
		delete(body, "Region")
	}
	switch subtype {
	case "SQS-SendMessage":
		if value, ok := body["DelaySeconds"]; ok {
			delay, err := strconv.Atoi(value.(string))
			if err != nil {
				return nil, fmt.Errorf("invalid SQS DelaySeconds: %w", err)
			}
			body["DelaySeconds"] = delay
		}
		for _, name := range []string{"MessageAttributes", "MessageSystemAttributes"} {
			if err := parseHTTPServiceObject(body, name, new(doc)); err != nil {
				return nil, err
			}
		}
	case "EventBridge-PutEvents":
		if err := parseHTTPServiceObject(body, "Resources", new([]string)); err != nil {
			return nil, err
		}
		if value, ok := body["Time"]; ok {
			if seconds, err := strconv.ParseFloat(value.(string), 64); err == nil {
				body["Time"] = seconds
			}
		}
		body = doc{"Entries": []doc{body}}
	case "StepFunctions-StartExecution":
		for _, key := range []string{"Input", "Name", "StateMachineArn", "TraceHeader"} {
			if v, ok := body[key]; ok {
				delete(body, key)
				body[strings.ToLower(key[:1])+key[1:]] = v
			}
		}
	}
	data, _ := json.Marshal(body)
	req := httptest.NewRequestWithContext(inv.r.Context(), "POST", "/", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/x-amz-json-"+action.version)
	req.Header.Set("X-Amz-Target", action.target+"."+action.operation)
	if err := signLocal(inv.r.Context(), req, data, inv.loc.account, region, action.service, inv.started); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	inv.s.opts.Edge().ServeHTTP(rec, req)
	return &upstream{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}, nil
}

func parseHTTPServiceObject(body doc, name string, target any) error {
	value, ok := body[name]
	if !ok {
		return nil
	}
	if err := json.Unmarshal([]byte(value.(string)), target); err != nil {
		return fmt.Errorf("invalid %s: %w", name, err)
	}
	body[name] = target
	return nil
}

func (inv *httpInvocation) domain() string {
	if d := infoOf(inv.r).domain; d != "" {
		return d
	}
	if host, _, _ := strings.Cut(strings.ToLower(inv.r.Host), ":"); gateway.IsExecuteAPIHost(host) {
		return host
	}
	return inv.apiID + ".execute-api." + inv.loc.region + ".localhost"
}

func (inv *httpInvocation) httpContext() doc {
	authorizer := inv.authorizer
	if values := obj(authorizer, "lambda"); values != nil {
		authorizer = values
	} else if values := obj(authorizer, "jwt"); values != nil {
		authorizer = values
	}
	return doc{"accountId": inv.loc.account, "apiId": inv.apiID, "stage": inv.stageName, "requestId": inv.requestID,
		"routeKey": str(inv.route, "routeKey"), "httpMethod": inv.r.Method, "path": inv.r.URL.Path,
		"protocol": inv.r.Proto, "domainName": inv.domain(), "domainPrefix": inv.apiID,
		"requestTime":      inv.started.Format("02/Jan/2006:15:04:05 -0700"),
		"requestTimeEpoch": inv.started.UnixMilli(), "status": inv.w.status, "responseLength": inv.w.bytes,
		"responseLatency": inv.s.now().Sub(inv.started).Milliseconds(),
		"integration":     doc{"status": inv.integrationStatus, "latency": inv.integrationLatency.Milliseconds()},
		"identity":        doc{"sourceIp": clientIP(inv.r), "userAgent": inv.r.UserAgent()},
		"authorizer":      inv.authorizer}
}

func (inv *httpInvocation) writeAccess() {
	inv.s.requestMetrics(inv.r.Context(), inv.loc, "ApiId", inv.apiID, inv.stageName, inv.w.status, inv.started)

	settings := obj(inv.stage, "accessLogSettings")
	group, ok := gateway.LogGroupOf(str(settings, "destinationArn"))
	if !ok || inv.s.opts.Logs == nil {
		return
	}
	line := formatAccessLog(str(settings, "format"), func(name string) (string, bool) {
		return httpLookupString(inv.httpContext(), name)
	})
	inv.s.writeLog(context.WithoutCancel(inv.r.Context()), inv.loc, group, inv.apiID+"_"+inv.stageName, inv.s.now(), line)
}

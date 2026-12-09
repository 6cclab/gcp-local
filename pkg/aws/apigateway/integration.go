package apigateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
	"github.com/6cclab/stackyard/pkg/aws/apigateway/vtl"
)

func (s *Service) lambda() Lambda {
	if s.opts.Lambda == nil {
		return nil
	}
	return s.opts.Lambda()
}

// render runs a mapping template over a body, with the request's parameters,
// $context (with errCtx as its error member, when given) and stage variables.
func (inv *invocation) render(tmpl, body string, errCtx map[string]any) (string, error) {
	req := vtl.Request{Body: body, Path: inv.pathParams, Query: map[string]string{}, Header: map[string]string{}}
	for k, v := range inv.r.URL.Query() {
		req.Query[k] = v[len(v)-1]
	}
	for k, v := range inv.r.Header {
		req.Header[k] = v[0]
	}
	ctx := inv.contextMap()
	if errCtx != nil {
		ctx["error"] = errCtx
	}
	return vtl.Render(tmpl, vtl.Env(req, ctx, inv.stageVars))
}

// proxyEvent is the API Gateway REST event Lambda proxy integrations get.
func (inv *invocation) proxyEvent() doc {
	r := inv.r
	headers, multi := doc{}, doc{}
	for k, v := range r.Header {
		headers[k] = v[len(v)-1]
		list := make([]any, len(v))
		for i, x := range v {
			list[i] = x
		}
		multi[k] = list
	}
	if r.Host != "" {
		headers["Host"], multi["Host"] = r.Host, []any{r.Host}
	}
	var query, multiQuery any
	if q := r.URL.Query(); len(q) > 0 {
		qs, mqs := doc{}, doc{}
		for k, v := range q {
			qs[k] = v[len(v)-1]
			list := make([]any, len(v))
			for i, x := range v {
				list[i] = x
			}
			mqs[k] = list
		}
		query, multiQuery = qs, mqs
	}
	var pathParams, stageVars any
	if len(inv.pathParams) > 0 {
		m := doc{}
		for k, v := range inv.pathParams {
			m[k] = v
		}
		pathParams = m
	}
	if len(inv.stageVars) > 0 {
		m := doc{}
		for k, v := range inv.stageVars {
			m[k] = v
		}
		stageVars = m
	}
	now := inv.s.now()
	identity := doc{"sourceIp": inv.identity["sourceIp"], "userAgent": inv.identity["userAgent"], "accessKey": nil, "caller": nil,
		"cognitoAuthenticationProvider": nil, "cognitoAuthenticationType": nil, "cognitoIdentityId": nil, "cognitoIdentityPoolId": nil,
		"principalOrgId": nil, "user": nil, "userArn": nil}
	for _, k := range []string{"accessKey", "caller", "user", "userArn", "apiKey", "apiKeyId"} {
		if v, ok := inv.identity[k]; ok {
			identity[k] = v
		}
	}
	authorizer := doc{}
	for k, v := range inv.authorizer {
		authorizer[k] = v
	}
	if inv.claims != nil {
		authorizer["claims"] = inv.claims
	}
	rc := doc{
		"accountId": inv.loc.account, "resourceId": inv.resource.ID, "stage": inv.stageName, "requestId": inv.requestID,
		"extendedRequestId": inv.requestID, "requestTime": now.Format("02/Jan/2006:15:04:05 -0700"), "requestTimeEpoch": float64(now.UnixMilli()),
		"identity": identity, "path": "/" + inv.stageName + inv.path, "resourcePath": inv.resource.Path, "httpMethod": inv.httpMethod,
		"apiId": inv.apiID, "protocol": "HTTP/1.1", "domainName": inv.domainName(), "domainPrefix": inv.domainPrefix(),
	}
	if len(authorizer) > 0 {
		rc["authorizer"] = authorizer
	}
	event := doc{"resource": inv.resource.Path, "path": inv.path, "httpMethod": inv.httpMethod, "headers": headers, "multiValueHeaders": multi,
		"queryStringParameters": query, "multiValueQueryStringParameters": multiQuery, "pathParameters": pathParams,
		"stageVariables": stageVars, "requestContext": rc}
	if len(inv.body) == 0 {
		event["body"] = nil
		event["isBase64Encoded"] = false
	} else if inv.isBinary(r.Header.Get("Content-Type")) {
		event["body"], event["isBase64Encoded"] = b64(inv.body), true
	} else {
		event["body"], event["isBase64Encoded"] = string(inv.body), false
	}
	return event
}

// integrate runs the method's integration and answers the request.
func (inv *invocation) integrate() {
	i := obj(inv.method, "methodIntegration")
	if i == nil {
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	start := inv.s.now()
	defer func() { inv.integTime = inv.s.now().Sub(start) }()
	switch str(i, "type") {
	case "AWS_PROXY":
		inv.lambdaProxy(i)
	case "HTTP_PROXY":
		inv.httpProxy(i)
	default:
		inv.custom(i)
	}
}

// ---- Lambda proxy ----

func (inv *invocation) lambdaProxy(i doc) {
	arn := lambdaARNFromURI(inv.expandVars(str(i, "uri")))
	if arn == "" {
		log.Printf("apigateway: an AWS_PROXY integration on %s has the URI %q, which aws-local can't serve: only Lambda functions are supported", inv.apiID, str(i, "uri"))
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	lambda := inv.s.lambda()
	if lambda == nil {
		log.Printf("apigateway: %s needs Lambda, which isn't running in this aws-local", arn)
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	payload, _ := json.Marshal(inv.proxyEvent())
	out, fnErr, err := lambda.Invoke(inv.r.Context(), arn, payload)
	if err != nil {
		log.Printf("apigateway: invoke %s: %v", arn, err)
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	if fnErr != "" {
		log.Printf("apigateway: %s failed (%s): %s", arn, fnErr, out)
		inv.integStatus = 502
		inv.badGateway()
		return
	}
	inv.integStatus = 200
	var resp doc
	if err := json.Unmarshal(out, &resp); err != nil {
		log.Printf("apigateway: %s returned a response that isn't a JSON object: %.200s", arn, out)
		inv.badGateway()
		return
	}
	status := 200
	switch code := resp["statusCode"].(type) {
	case float64:
		status = int(code)
	case string:
		n, err := strconv.Atoi(code)
		if err != nil {
			inv.malformed(arn, "statusCode isn't a number")
			return
		}
		status = n
	default:
		inv.malformed(arn, "it has no statusCode")
		return
	}
	if status < 100 || status > 599 {
		inv.malformed(arn, "statusCode is out of range")
		return
	}
	h := inv.w.Header()
	for k, v := range obj(resp, "headers") {
		h.Set(k, fmt.Sprint(v))
	}
	for k, v := range obj(resp, "multiValueHeaders") {
		h.Del(k)
		for _, x := range listOf(v) {
			h.Add(k, fmt.Sprint(x))
		}
	}
	body := []byte(nil)
	switch b := resp["body"].(type) {
	case nil:
	case string:
		body = []byte(b)
	default:
		inv.malformed(arn, "body isn't a string")
		return
	}
	if boolean(resp, "isBase64Encoded") {
		if inv.acceptsBinary(h.Get("Content-Type")) {
			decoded, err := b64decode(string(body))
			if err != nil {
				inv.malformed(arn, "isBase64Encoded is true but body isn't base64")
				return
			}
			body = decoded
		}
	}
	h.Set("X-Amzn-Requestid", inv.requestID)
	inv.w.WriteHeader(status)
	inv.w.Write(body)
}

// acceptsBinary reports whether a base64 body is decoded: the response's
// Content-Type or the request's Accept header is a binary media type.
func (inv *invocation) acceptsBinary(contentType string) bool {
	if contentType != "" && inv.isBinary(contentType) {
		return true
	}
	for _, a := range strings.Split(inv.r.Header.Get("Accept"), ",") {
		if inv.isBinary(a) {
			return true
		}
	}
	return false
}

func (inv *invocation) malformed(arn, why string) {
	log.Printf("apigateway: %s returned a malformed Lambda proxy response: %s", arn, why)
	inv.badGateway()
}

func (inv *invocation) badGateway() {
	inv.errorType, inv.errorMsg = "INTEGRATION_FAILURE", "Internal server error"
	h := inv.w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Amzn-Errortype", "InternalServerErrorException")
	h.Set("X-Amzn-Requestid", inv.requestID)
	inv.w.WriteHeader(502)
	io.WriteString(inv.w, `{"message": "Internal server error"}`)
}

// ---- parameter mapping ----

// integrationParams applies the integration's requestParameters to the
// method request: the headers, query parameters and path parameters it sends.
func (inv *invocation) integrationParams(i doc) (header, query, path map[string]string) {
	header, query, path = map[string]string{}, map[string]string{}, map[string]string{}
	for target, expr := range obj(i, "requestParameters") {
		value := inv.evalMapping(fmt.Sprint(expr), nil)
		switch {
		case strings.HasPrefix(target, "integration.request.header."):
			header[strings.TrimPrefix(target, "integration.request.header.")] = value
		case strings.HasPrefix(target, "integration.request.querystring."):
			query[strings.TrimPrefix(target, "integration.request.querystring.")] = value
		case strings.HasPrefix(target, "integration.request.path."):
			path[strings.TrimPrefix(target, "integration.request.path.")] = value
		}
	}
	return
}

// ---- HTTP proxy ----

// upstream is what an integration's backend answered.
type upstream struct {
	status  int
	header  http.Header
	body    []byte
	pattern string // what selectionPattern is matched against
	lambda  bool
}

func (inv *invocation) httpURL(i doc, path map[string]string, query map[string]string, passQuery bool) (string, error) {
	raw := inv.expandVars(str(i, "uri"))
	for k, v := range path {
		raw = strings.ReplaceAll(raw, "{"+k+"}", strings.ReplaceAll(url.PathEscape(v), "%2F", "/"))
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("the integration URI %q isn't an http or https URL", raw)
	}
	q := u.Query()
	if passQuery {
		for k, v := range inv.r.URL.Query() {
			for _, x := range v {
				q.Add(k, x)
			}
		}
	}
	for k, v := range query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (inv *invocation) callHTTP(i doc, method, rawURL string, header map[string]string, passHeaders bool, body []byte) (*upstream, error) {
	timeout := time.Duration(num(i, "timeoutInMillis")) * time.Millisecond
	if timeout <= 0 {
		timeout = 29 * time.Second
	}
	ctx, cancel := context.WithTimeout(inv.r.Context(), timeout)
	defer cancel()
	ctx = inv.s.withTLS(ctx, inv.loc.account, i)
	// A VPC link sends the request to the listener of its load balancer that
	// takes the URI's port. Without load balancers to resolve, the request
	// goes to the URI, which the client allows only on private networks.
	if str(i, "connectionType") == "VPC_LINK" {
		id := inv.expandVars(str(i, "connectionId"))
		link, err := inv.st.get("vpclink", "", id)
		if err != nil {
			return nil, fmt.Errorf("the integration uses the VPC link %q, which doesn't exist", id)
		}
		if ctx, err = inv.restVPCLink(ctx, link, rawURL); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if cert := inv.clientCertificateHeader(); cert != "" {
		req.Header.Set(ClientCertificateHeader, cert)
	}
	if passHeaders {
		for k, v := range inv.r.Header {
			switch http.CanonicalHeaderKey(k) {
			case "Connection", "Keep-Alive", "Transfer-Encoding", "Upgrade", "Te", "Trailer", "Proxy-Authorization", "Content-Length", "Accept-Encoding":
				continue
			}
			req.Header[k] = v
		}
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := inv.s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRequest))
	if err != nil {
		return nil, err
	}
	return &upstream{status: resp.StatusCode, header: resp.Header, body: data, pattern: strconv.Itoa(resp.StatusCode)}, nil
}

// upstreamFailure answers a backend that couldn't be reached.
func (inv *invocation) upstreamFailure(err error) {
	log.Printf("apigateway: %s %s on %s/%s: %v", inv.httpMethod, inv.path, inv.apiID, inv.stageName, err)
	var rule *gateway.NetworkRuleError
	var private *privateError
	switch {
	case errors.As(err, &private):
		inv.fail("API_CONFIGURATION_ERROR", "")
	case errors.As(err, &rule):
		inv.errorType, inv.errorMsg = "INTEGRATION_FAILURE", rule.Error()
		h := inv.w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("X-Amzn-Requestid", inv.requestID)
		inv.w.WriteHeader(502)
		json.NewEncoder(inv.w).Encode(doc{"message": rule.Error()})
	case errors.Is(err, context.DeadlineExceeded):
		inv.fail("INTEGRATION_TIMEOUT", "Endpoint request timed out")
	default:
		inv.fail("INTEGRATION_FAILURE", "Network error communicating with endpoint")
	}
}

func (inv *invocation) httpProxy(i doc) {
	header, query, path := inv.integrationParams(i)
	rawURL, err := inv.httpURL(i, path, query, true)
	if err != nil {
		log.Printf("apigateway: %v", err)
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	method := str(i, "httpMethod")
	if method == "" || method == "ANY" {
		method = inv.httpMethod
	}
	up, err := inv.callHTTP(i, method, rawURL, header, true, inv.body)
	if err != nil {
		inv.upstreamFailure(err)
		return
	}
	inv.integStatus = up.status
	h := inv.w.Header()
	for k, v := range up.header {
		switch http.CanonicalHeaderKey(k) {
		case "Connection", "Keep-Alive", "Transfer-Encoding", "Content-Length":
			continue
		}
		h[k] = v
	}
	h.Set("X-Amzn-Requestid", inv.requestID)
	inv.w.WriteHeader(up.status)
	inv.w.Write(up.body)
}

// ---- custom integrations: AWS, HTTP and MOCK ----

// requestBody applies the integration's request template for the request's
// Content-Type, or passes the body through as passthroughBehavior says. ok is
// false when it has answered the request.
func (inv *invocation) requestBody(i doc) (body string, ok bool) {
	ct := mediaType(inv.r.Header.Get("Content-Type"))
	if ct == "" {
		ct = "application/json"
	}
	templates := obj(i, "requestTemplates")
	raw := string(inv.body)
	if str(i, "contentHandling") == "CONVERT_TO_BINARY" {
		if decoded, err := b64decode(raw); err == nil {
			raw = string(decoded)
		}
	} else if str(i, "contentHandling") == "CONVERT_TO_TEXT" {
		raw = b64(inv.body)
	}
	tmpl, found := templates[ct].(string)
	if !found {
		tmpl, found = templates["$default"].(string)
	}
	if found {
		out, err := inv.render(tmpl, raw, nil)
		if err != nil {
			inv.templateFailure(err)
			return "", false
		}
		return out, true
	}
	switch str(i, "passthroughBehavior") {
	case "NEVER":
		inv.fail("UNSUPPORTED_MEDIA_TYPE", "")
		return "", false
	case "WHEN_NO_TEMPLATES":
		if len(templates) > 0 {
			inv.fail("UNSUPPORTED_MEDIA_TYPE", "")
			return "", false
		}
	}
	return raw, true
}

func (inv *invocation) custom(i doc) {
	body, ok := inv.requestBody(i)
	if !ok {
		return
	}
	var up *upstream
	switch str(i, "type") {
	case "MOCK":
		var m doc
		status := 200
		if err := json.Unmarshal([]byte(body), &m); err != nil || m == nil || m["statusCode"] == nil {
			log.Printf("apigateway: a MOCK integration on %s %s needs a request template that makes {\"statusCode\": 200}, and got %q", inv.httpMethod, inv.resource.Path, body)
			inv.fail("API_CONFIGURATION_ERROR", "")
			return
		}
		status = int(num(m, "statusCode"))
		up = &upstream{status: status, header: http.Header{}, body: []byte(body), pattern: strconv.Itoa(status)}
	case "AWS":
		var err error
		if up, err = inv.callAWS(i, body); err != nil {
			inv.upstreamFailure(err)
			return
		}
	case "HTTP":
		header, query, path := inv.integrationParams(i)
		rawURL, err := inv.httpURL(i, path, query, false)
		if err != nil {
			log.Printf("apigateway: %v", err)
			inv.fail("API_CONFIGURATION_ERROR", "")
			return
		}
		method := str(i, "httpMethod")
		if method == "" || method == "ANY" {
			method = inv.httpMethod
		}
		if _, set := header["Content-Type"]; !set && body != "" {
			header["Content-Type"] = "application/json"
		}
		if up, err = inv.callHTTP(i, method, rawURL, header, false, []byte(body)); err != nil {
			inv.upstreamFailure(err)
			return
		}
	default:
		log.Printf("apigateway: the integration type %q isn't served by aws-local", str(i, "type"))
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	inv.integStatus = up.status
	inv.respond(i, up)
}

// callAWS runs an AWS integration: a Lambda function, or another aws-local
// service called in-process on the edge.
func (inv *invocation) callAWS(i doc, body string) (*upstream, error) {
	uri := inv.expandVars(str(i, "uri"))
	if arn := lambdaARNFromURI(uri); arn != "" {
		lambda := inv.s.lambda()
		if lambda == nil {
			return nil, fmt.Errorf("%s needs Lambda, which isn't running in this aws-local", arn)
		}
		out, fnErr, err := lambda.Invoke(inv.r.Context(), arn, []byte(body))
		if err != nil {
			return nil, err
		}
		up := &upstream{status: 200, header: http.Header{}, body: out, lambda: true}
		if fnErr != "" {
			var e doc
			_ = json.Unmarshal(out, &e)
			up.pattern = str(e, "errorMessage")
			if up.pattern == "" {
				up.pattern = string(out)
			}
			up.status = 200
			inv.integStatus = 200
			up.header.Set("X-Amz-Function-Error", fnErr)
		}
		return up, nil
	}
	return inv.callService(i, uri, body)
}

type jsonService struct{ target, version string }

// jsonServices are the JSON-protocol services an action integration can call:
// API Gateway sets their X-Amz-Target from the action.
var jsonServices = map[string]jsonService{
	"dynamodb": {"DynamoDB_20120810", "1.0"}, "kinesis": {"Kinesis_20131202", "1.1"}, "states": {"AWSStepFunctions", "1.0"},
	"logs": {"Logs_20140328", "1.1"}, "events": {"AWSEvents", "1.1"}, "secretsmanager": {"secretsmanager", "1.1"},
	"ssm": {"AmazonSSM", "1.1"}, "kms": {"TrentService", "1.1"}, "firehose": {"Firehose_20150804", "1.1"},
}

// callService calls an aws-local service for an arn:aws:apigateway:REGION:SERVICE:action/NAME
// or :path/PATH integration, through the edge, in-process.
func (inv *invocation) callService(i doc, uri, body string) (*upstream, error) {
	parts := strings.SplitN(uri, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "apigateway" {
		return nil, fmt.Errorf("the AWS integration URI %q isn't arn:aws:apigateway:REGION:SERVICE:action/NAME or :path/PATH", uri)
	}
	service, rest := parts[4], parts[5]
	if inv.s.opts.Edge == nil || inv.s.opts.Edge() == nil {
		return nil, fmt.Errorf("the %s integration needs the aws-local edge, which isn't running here", service)
	}
	header, query, path := inv.integrationParams(i)
	target := &url.URL{Path: "/"}
	q := url.Values{}
	action := ""
	switch {
	case strings.HasPrefix(rest, "action/"):
		action = strings.TrimPrefix(rest, "action/")
		if a, extra, found := strings.Cut(action, "?"); found {
			action = a
			if ev, err := url.ParseQuery(extra); err == nil {
				for k, v := range ev {
					q[k] = v
				}
			}
		}
	case strings.HasPrefix(rest, "path/"):
		target.Path = "/" + strings.TrimPrefix(rest, "path/")
	default:
		return nil, fmt.Errorf("the AWS integration URI %q needs action/ or path/ after the service", uri)
	}
	for k, v := range path {
		target.Path = strings.ReplaceAll(target.Path, "{"+k+"}", v)
	}
	for k, v := range query {
		q.Set(k, v)
	}
	method := str(i, "httpMethod")
	if method == "" {
		method = "POST"
	}
	contentType := header["Content-Type"]
	js, isJSON := jsonServices[service]
	if isJSON {
		if contentType == "" {
			contentType = "application/x-amz-json-" + js.version
		}
	} else {
		if action != "" {
			q.Set("Action", action)
		}
		if contentType == "" {
			contentType = "application/x-www-form-urlencoded"
		}
	}
	target.RawQuery = q.Encode()
	req := httptest.NewRequest(method, target.String(), strings.NewReader(body)).WithContext(inv.r.Context())
	req.Host = "localhost"
	req.Header.Set("Content-Type", contentType)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if isJSON && action != "" {
		req.Header.Set("X-Amz-Target", js.target+"."+action)
	}
	if err := signLocal(inv.r.Context(), req, []byte(body), inv.loc.account, inv.loc.region, service, inv.s.now()); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	inv.s.opts.Edge().ServeHTTP(rec, req)
	res := rec.Result()
	data, _ := io.ReadAll(res.Body)
	return &upstream{status: res.StatusCode, header: res.Header, body: data, pattern: strconv.Itoa(res.StatusCode)}, nil
}

// selectResponse picks the integration response for what the backend
// answered: the first whose selectionPattern matches the whole of the
// backend's status (or a Lambda error's message), else the one with no
// pattern. A successful Lambda call only has the default to pick.
func selectResponse(responses doc, up *upstream) doc {
	codes := sortedKeys(responses)
	var fallback doc
	for _, code := range codes {
		r := responses[code].(map[string]any)
		pattern := str(r, "selectionPattern")
		if pattern == "" {
			if fallback == nil {
				fallback = r
			}
			continue
		}
		if up.lambda && up.header.Get("X-Amz-Function-Error") == "" {
			continue
		}
		if re, err := regexp.Compile("^(?:" + pattern + ")$"); err == nil && re.MatchString(up.pattern) {
			return r
		}
	}
	return fallback
}

// respond turns a backend's answer into the method response: the selected
// integration response's status, header mappings and body template.
func (inv *invocation) respond(i doc, up *upstream) {
	sel := selectResponse(obj(i, "integrationResponses"), up)
	if sel == nil {
		log.Printf("apigateway: no integration response matches %q on %s %s, and none is the default", up.pattern, inv.httpMethod, inv.resource.Path)
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	status, err := strconv.Atoi(str(sel, "statusCode"))
	if err != nil {
		inv.fail("API_CONFIGURATION_ERROR", "")
		return
	}
	body := string(up.body)
	switch str(sel, "contentHandling") {
	case "CONVERT_TO_BINARY":
		if decoded, err := b64decode(body); err == nil {
			body = string(decoded)
		}
	case "CONVERT_TO_TEXT":
		body = b64(up.body)
	}
	templates := obj(sel, "responseTemplates")
	ct := ""
	for _, accept := range strings.Split(inv.r.Header.Get("Accept"), ",") {
		if mt := mediaType(accept); mt != "" && templates[mt] != nil {
			ct = mt
			break
		}
	}
	if ct == "" && templates["application/json"] != nil {
		ct = "application/json"
	}
	if tmpl, ok := templates[ct].(string); ok && tmpl != "" {
		out, err := inv.render(tmpl, body, nil)
		if err != nil {
			inv.templateFailure(err)
			return
		}
		body = out
	}
	h := inv.w.Header()
	h.Set("Content-Type", "application/json")
	names := make([]string, 0)
	for k := range obj(sel, "responseParameters") {
		names = append(names, k)
	}
	sort.Strings(names)
	extra := func(expr string) (string, bool) {
		switch {
		case strings.HasPrefix(expr, "integration.response.header."):
			vals := up.header.Values(strings.TrimPrefix(expr, "integration.response.header."))
			if len(vals) == 0 {
				return "", false
			}
			return vals[0], true
		case expr == "integration.response.body":
			return string(up.body), true
		case strings.HasPrefix(expr, "integration.response.body."):
			var root any
			if json.Unmarshal(up.body, &root) != nil {
				return "", false
			}
			v, found := walkJSON(root, strings.Split(strings.TrimPrefix(expr, "integration.response.body."), "."))
			return fmtJSON(v), found
		}
		return "", false
	}
	for _, name := range names {
		if hn, ok := strings.CutPrefix(name, "method.response.header."); ok {
			h.Set(hn, inv.evalMapping(fmt.Sprint(obj(sel, "responseParameters")[name]), extra))
		}
	}
	h.Set("X-Amzn-Requestid", inv.requestID)
	inv.w.WriteHeader(status)
	io.WriteString(inv.w, body)
}

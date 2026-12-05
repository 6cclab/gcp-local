package apigateway

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var httpExpressionRef = regexp.MustCompile(`\$\{([A-Za-z0-9_.\[\]-]+)\}`)
var httpBodyIndex = regexp.MustCompile(`\[([0-9]+)\]`)

func (inv *httpInvocation) httpExpression(expr string, response *upstream) string {
	if expr == "" {
		return ""
	}
	if len(expr) >= 2 && expr[0] == '\'' && expr[len(expr)-1] == '\'' {
		return expr[1 : len(expr)-1]
	}
	if httpExpressionRef.MatchString(expr) {
		return httpExpressionRef.ReplaceAllStringFunc(expr, func(ref string) string {
			return inv.httpValue(ref[2:len(ref)-1], response)
		})
	}
	if name, ok := strings.CutPrefix(expr, "$"); ok {
		return inv.httpValue(name, response)
	}
	return expr
}

func (inv *httpInvocation) httpValue(name string, response *upstream) string {
	switch {
	case name == "request.path":
		return inv.r.URL.Path
	case name == "request.body":
		return string(inv.body)
	case strings.HasPrefix(name, "request.header."):
		key := strings.TrimPrefix(name, "request.header.")
		if strings.EqualFold(key, "Host") {
			return inv.r.Host
		}
		return strings.Join(inv.r.Header.Values(key), ",")
	case strings.HasPrefix(name, "request.querystring."):
		return strings.Join(inv.r.URL.Query()[strings.TrimPrefix(name, "request.querystring.")], ",")
	case strings.HasPrefix(name, "request.path."):
		return inv.params[strings.TrimPrefix(name, "request.path.")]
	case strings.HasPrefix(name, "request.body."):
		value, _ := httpBodyValue(inv.body, strings.TrimPrefix(name, "request.body."))
		return value
	case strings.HasPrefix(name, "stageVariables."):
		return str(obj(inv.stage, "stageVariables"), strings.TrimPrefix(name, "stageVariables."))
	case strings.HasPrefix(name, "context."):
		value, _ := httpLookupString(inv.httpContext(), strings.TrimPrefix(name, "context."))
		return value
	case response == nil:
		return ""
	case name == "response.body":
		return string(response.body)
	case strings.HasPrefix(name, "response.body."):
		value, _ := httpBodyValue(response.body, strings.TrimPrefix(name, "response.body."))
		return value
	case strings.HasPrefix(name, "response.header."):
		return strings.Join(response.header.Values(strings.TrimPrefix(name, "response.header.")), ",")
	case name == "response.statuscode":
		return strconv.Itoa(response.status)
	default:
		return ""
	}
}

func httpBodyValue(body []byte, path string) (string, bool) {
	var value any
	if json.Unmarshal(body[:min(len(body), 100<<10)], &value) != nil {
		return "", false
	}
	return httpLookupString(value, strings.TrimPrefix(httpBodyIndex.ReplaceAllString(path, ".$1"), "."))
}

func httpLookupString(value any, path string) (string, bool) {
	value, ok := walkJSON(value, strings.Split(path, "."))
	if !ok || value == nil {
		return "", false
	}
	if s, ok := value.(string); ok {
		return s, true
	}
	b, err := json.Marshal(value)
	return string(b), err == nil
}

func (inv *httpInvocation) expandHTTPStageVariables(uri string) string {
	return stageVarPattern.ReplaceAllStringFunc(uri, func(expr string) string {
		return inv.httpExpression(expr, nil)
	})
}

func (inv *httpInvocation) mapHTTPRequest(mappings doc) *http.Request {
	if len(mappings) == 0 {
		return inv.r
	}
	req := inv.r.Clone(inv.r.Context())
	query := req.URL.Query()
	queryChanged := false
	for _, key := range sortedKeys(mappings) {
		action, field, _ := strings.Cut(key, ":")
		value := inv.httpExpression(str(mappings, key), nil)
		if action == "overwrite" && field == "path" && strings.HasPrefix(value, "/") {
			req.URL.Path, req.URL.RawPath = value, ""
			continue
		}
		location, name, _ := strings.Cut(field, ".")
		if name == "" {
			continue
		}
		switch location {
		case "header":
			if !httpReservedHeader(name) {
				httpMapValue(req.Header, action, http.CanonicalHeaderKey(name), value)
			}
		case "querystring":
			httpMapValue(query, action, name, value)
			queryChanged = true
		}
	}
	if queryChanged {
		req.URL.RawQuery = query.Encode()
	}
	return req
}

func (inv *httpInvocation) mapHTTPResponse(up *upstream, mappings doc) {
	original := *up
	original.header = up.header.Clone()
	for _, key := range sortedKeys(mappings) {
		action, field, _ := strings.Cut(key, ":")
		value := inv.httpExpression(str(mappings, key), &original)
		if code, err := strconv.Atoi(value); key == "overwrite:statuscode" && err == nil && code >= 200 && code <= 599 {
			up.status = code
		}
		if name, ok := strings.CutPrefix(field, "header."); ok && name != "" && !httpReservedHeader(name) {
			httpMapValue(up.header, action, http.CanonicalHeaderKey(name), value)
		}
	}
}

func httpMapValue(values map[string][]string, action, key, value string) {
	switch action {
	case "overwrite":
		values[key] = []string{value}
	case "append":
		values[key] = append(values[key], value)
	case "remove":
		delete(values, key)
	}
}

func httpReservedHeader(name string) bool {
	name = strings.ToLower(name)
	for _, prefix := range []string{"access-control-", "x-amz-", "x-amzn-", "x-forwarded-"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return httpHopHeader(name) || slices.Contains([]string{"authorization", "content-encoding", "content-length", "host", "origin", "via"}, name)
}

func applyHTTPCORS(header http.Header, r *http.Request, cors doc, preflight bool) {
	if cors == nil {
		return
	}
	for key := range header {
		if strings.HasPrefix(strings.ToLower(key), "access-control-") {
			delete(header, key)
		}
	}
	if r.Method == "OPTIONS" && !preflight {
		return
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	allowed := ""
	for _, pattern := range strList(cors, "allowOrigins") {
		switch {
		case pattern == "*":
			allowed = "*"
		case pattern == origin || ((pattern == "https://*" || pattern == "http://*") && strings.HasPrefix(origin, strings.TrimSuffix(pattern, "*"))):
			allowed = origin
		}
		if allowed != "" {
			break
		}
	}
	if allowed == "" {
		return
	}
	allowMethods := strList(cors, "allowMethods")
	if preflight && !slices.Contains(allowMethods, "*") && !slices.Contains(allowMethods, r.Header.Get("Access-Control-Request-Method")) {
		return
	}
	header.Set("Access-Control-Allow-Origin", allowed)
	if allowed != "*" {
		header.Add("Vary", "Origin")
	}
	if boolean(cors, "allowCredentials") {
		header.Set("Access-Control-Allow-Credentials", "true")
	}
	if preflight {
		header.Set("Access-Control-Allow-Methods", strings.Join(allowMethods, ","))
		if names := strList(cors, "allowHeaders"); len(names) > 0 {
			header.Set("Access-Control-Allow-Headers", strings.Join(names, ","))
		}
		if _, ok := cors["maxAge"]; ok {
			header.Set("Access-Control-Max-Age", strconv.Itoa(int(num(cors, "maxAge"))))
		}
	} else if names := strList(cors, "exposeHeaders"); len(names) > 0 {
		header.Set("Access-Control-Expose-Headers", strings.Join(names, ","))
	}
}

package apigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) initHTTPTable() {
	s.httpTable = protocol.NewTable("apigatewayv2")
	for _, binding := range httpBindings {
		protocol.Register(s.httpTable, binding.op, func(ctx context.Context, in *input) (*doc, error) {
			out, err := s.callHTTP(ctx, binding, in.fields)
			return &out, err
		})
	}
}

// HTTPTable is the HTTP API control plane's operation table.
func (s *Service) HTTPTable() *protocol.Table { return s.httpTable }

// HTTPHandler serves the API Gateway v2 control plane.
func (s *Service) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/")
		for i, part := range parts {
			parts[i], _ = url.PathUnescape(part)
		}
		for _, binding := range httpBindings {
			if binding.method != r.Method {
				continue
			}
			labels, ok := httpLabels(binding.path, parts)
			if !ok {
				continue
			}
			s.serveHTTPControl(w, r, binding, labels)
			return
		}
		writeError(w, notFound("Not Found"))
	})
}

func httpLabels(pattern string, parts []string) (doc, bool) {
	segments := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	if len(segments) != len(parts) {
		return nil, false
	}
	labels := doc{}
	for i, segment := range segments {
		if strings.HasPrefix(segment, "{") {
			labels[segment[1:len(segment)-1]] = parts[i]
		} else if segment != parts[i] {
			return nil, false
		}
	}
	return labels, true
}

func (s *Service) serveHTTPControl(w http.ResponseWriter, r *http.Request, b httpBinding, labels doc) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, badRequest("Couldn't read the request body: %v", err))
		return
	}
	fields := doc{}
	if len(strings.TrimSpace(string(data))) > 0 {
		if json.Unmarshal(data, &fields) != nil || fields == nil {
			writeError(w, badRequest("Invalid request body"))
			return
		}
	}
	for key, values := range r.URL.Query() {
		switch key {
		case "tagKeys":
			fields[key] = values
		case "includeExtensions", "failOnWarnings":
			fields[key] = values[0] == "true"
		default:
			fields[key] = values[0]
		}
	}
	maps.Copy(fields, labels)
	op, _ := s.httpTable.Op(b.op)
	in := op.NewInput().(*input)
	in.fields = fields
	result, err := op.Call(r.Context(), in)
	if err != nil {
		writeError(w, err)
		return
	}
	out := *result.(*doc)
	w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
	switch {
	case b.op == "ExportApi":
		w.Header().Set("Content-Type", str(out, "contentType"))
		w.WriteHeader(b.status)
		io.WriteString(w, str(out, "body"))
	case b.status == 204 || b.status == 202 || b.op == "TagResource":
		w.WriteHeader(b.status)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(b.status)
		json.NewEncoder(w).Encode(out)
	}
}

func httpFields(in doc, fields string) doc {
	out := doc{}
	for field := range strings.FieldsSeq(fields) {
		if value, ok := in[field]; ok && value != nil {
			out[field] = value
		}
	}
	return out
}

func (s *Service) callHTTP(ctx context.Context, b httpBinding, in doc) (doc, error) {
	if !s.begin() {
		return nil, apiError(503, "ServiceUnavailableException", "Service Unavailable")
	}
	defer s.active.Done()
	in = httpFields(in, b.fields)
	for field := range strings.FieldsSeq(b.required) {
		if value, ok := in[field].(string); in[field] == nil || (ok && value == "") {
			return nil, badRequest("%s is required", field)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	caller := protocol.CallerFrom(ctx)
	st, err := s.store(caller)
	if err != nil {
		return nil, err
	}
	var out doc
	switch {
	case strings.HasPrefix(b.path, "/v2/tags/"):
		out, err = s.httpTags(st, b.op, in)
	case strings.HasPrefix(b.path, "/v2/domainnames"), strings.HasPrefix(b.path, "/v2/vpclinks"):
		out, err = s.httpRegional(st, b, in)
	default:
		out, err = s.httpAPIControl(st, caller, b, in)
	}
	if err != nil || b.op == "ExportApi" {
		return out, err
	}
	return httpFields(out, b.outputs), nil
}

func httpList(in doc, items []doc) (doc, error) {
	rawLimit := str(in, "maxResults")
	in = doc{"position": str(in, "nextToken"), "limit": rawLimit}
	if rawLimit != "" && (num(in, "limit") < 1 || num(in, "limit") > 500) {
		return nil, badRequest("Invalid maxResults: %s", rawLimit)
	}
	items, next, err := page(in, items)
	if err != nil {
		return nil, err
	}
	out := doc{"items": toAny(items)}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func httpRows(rows doc) []doc {
	items := make([]doc, 0, len(rows))
	for _, id := range sortedKeys(rows) {
		items = append(items, public(obj(rows, id)))
	}
	return items
}

const httpAPIKind = "httpapi"
const httpRouteSelection = "$request.method $request.path"

func validHTTPRouteSelection(expr string) bool {
	return expr == httpRouteSelection || expr == "${request.method} ${request.path}"
}

func (s *Service) httpAPIControl(st store, c protocol.Caller, b httpBinding, in doc) (doc, error) {
	id := str(in, "apiId")
	switch b.op {
	case "GetApis":
		apis, err := st.list(httpAPIKind, "")
		if err != nil {
			return nil, err
		}
		for i, api := range apis {
			apis[i] = public(api)
		}
		return httpList(in, apis)
	case "CreateApi", "ImportApi":
		var err error
		id, err = s.newID()
		if err != nil {
			return nil, err
		}
		api := doc{"apiId": id, "apiEndpoint": strings.TrimSuffix(s.InvokeURL(id, c.Region, ""), "/"),
			"createdDate": s.now().Format(httpDateFormat), "apiGatewayManaged": false,
			"protocolType": "HTTP", "routeSelectionExpression": httpRouteSelection, "apiKeySelectionExpression": "$request.header.x-api-key",
			"disableExecuteApiEndpoint": false, "ipAddressType": "ipv4", "tags": doc{}}
		if b.op == "ImportApi" {
			err = s.httpImport(api, in)
		} else {
			switch str(in, "protocolType") {
			case "HTTP":
			case "WEBSOCKET":
				api["protocolType"] = "WEBSOCKET"
				api["apiEndpoint"] = "ws" + strings.TrimPrefix(str(api, "apiEndpoint"), "http")
				delete(api, "routeSelectionExpression")
			default:
				return nil, badRequest("Invalid protocol type %q. Valid types are HTTP and WEBSOCKET.", str(in, "protocolType"))
			}
			maps.Copy(api, httpFields(in, "name description version corsConfiguration tags routeSelectionExpression apiKeySelectionExpression disableExecuteApiEndpoint ipAddressType"))
			if str(api, "protocolType") == "WEBSOCKET" {
				if str(api, "routeSelectionExpression") == "" {
					return nil, badRequest("RouteSelectionExpression is required for WebSocket APIs.")
				}
				if str(in, "target") != "" || str(in, "routeKey") != "" || api["corsConfiguration"] != nil {
					return nil, badRequest("WebSocket APIs don't take a target, a route key or a CORS configuration.")
				}
			}
			if !validRouteSelection(api, str(api, "routeSelectionExpression")) {
				return nil, badRequest("Invalid route selection expression for %s APIs", protocolName(api))
			}
			if target := str(in, "target"); target != "" {
				err = s.httpQuickCreate(api, in, target)
			}
		}
		if err != nil {
			return nil, err
		}
		if err := st.put(httpAPIKind, "", id, api); err != nil {
			return nil, err
		}
		s.httpLocations.Store(id, location{c.Account, c.Region})
		return api, nil
	}
	api, err := st.get(httpAPIKind, "", id)
	if errors.Is(err, errMissing) {
		return nil, notFound("Invalid API identifier specified %s:%s", c.Account, id)
	}
	if err != nil {
		return nil, err
	}
	switch b.op {
	case "GetApi":
		return api, nil
	case "DeleteApi":
		return nil, st.del(httpAPIKind, "", id)
	case "ExportApi":
		return httpExport(api, in)
	case "UpdateApi":
		if expr := str(in, "routeSelectionExpression"); expr != "" && !validRouteSelection(api, expr) {
			return nil, badRequest("Invalid route selection expression for %s APIs", protocolName(api))
		}
		maps.Copy(api, httpFields(in, "name description version corsConfiguration routeSelectionExpression apiKeySelectionExpression disableExecuteApiEndpoint ipAddressType"))
		err = s.httpAutoDeploy(api)
	case "DeleteCorsConfiguration":
		delete(api, "corsConfiguration")
		err = s.httpAutoDeploy(api)
	case "ReimportApi":
		if err = s.httpImport(api, in); err == nil {
			err = s.httpAutoDeploy(api)
		}
	default:
		var out doc
		out, err = s.httpChild(api, b, in)
		if err != nil || b.method == http.MethodGet {
			return out, err
		}
		return out, st.put(httpAPIKind, "", id, api)
	}
	if err != nil {
		return nil, err
	}
	return api, st.put(httpAPIKind, "", id, api)
}

const httpDateFormat = "2006-01-02T15:04:05.999Z07:00"

func (s *Service) httpQuickCreate(api, in doc, target string) error {
	integrationID, err := s.newID()
	if err != nil {
		return err
	}
	routeID, err := s.newID()
	if err != nil {
		return err
	}
	key := str(in, "routeKey")
	if key == "" {
		key = "$default"
	}
	integration := doc{"integrationId": integrationID, "integrationUri": target, "integrationType": "HTTP_PROXY",
		"integrationMethod": "ANY", "payloadFormatVersion": "1.0", "apiGatewayManaged": true}
	if httpLambdaARN(target) != "" {
		integration["integrationType"], integration["integrationMethod"], integration["payloadFormatVersion"] = "AWS_PROXY", "POST", "2.0"
	}
	maps.Copy(integration, httpFields(in, "credentialsArn"))
	if err := validateHTTPIntegration(integration); err != nil {
		return err
	}
	if !validHTTPRouteKey(key) {
		return badRequest("Invalid route key: %s", key)
	}
	ensure(api, "_integrations")[integrationID] = integration
	ensure(api, "_routes")[routeID] = doc{"routeId": routeID, "routeKey": key, "target": "integrations/" + integrationID,
		"apiGatewayManaged": true, "authorizationType": "NONE", "apiKeyRequired": false}
	ensure(api, "_stages")["$default"] = doc{"stageName": "$default", "autoDeploy": true, "apiGatewayManaged": true,
		"createdDate": s.now().Format(httpDateFormat), "tags": doc{}}
	return s.httpAutoDeploy(api)
}

type httpResource struct {
	collection, id, label string
}

var httpResources = map[string]httpResource{
	"routes":               {"_routes", "routeId", "route"},
	"integrations":         {"_integrations", "integrationId", "integration"},
	"authorizers":          {"_authorizers", "authorizerId", "authorizer"},
	"stages":               {"_stages", "stageName", "stage"},
	"deployments":          {"_deployments", "deploymentId", "deployment"},
	"integrationresponses": {"_integrationresponses", "integrationResponseId", "integration response"},
	"routeresponses":       {"_routeresponses", "routeResponseId", "route response"},
	"apimappings":          {"_apimappings", "apiMappingId", "API mapping"},
}

func (s *Service) httpChild(api doc, b httpBinding, in doc) (doc, error) {
	parts := strings.Split(b.path, "/")
	parent := api
	resource := httpResources[parts[4]]
	if len(parts) >= 7 && (parts[6] == "integrationresponses" || parts[6] == "routeresponses") {
		parent = obj(obj(api, resource.collection), str(in, resource.id))
		if parent == nil {
			return nil, notFound("Invalid %s identifier specified", resource.label)
		}
		resource = httpResources[parts[6]]
	}
	rows := ensure(parent, resource.collection)
	id := str(in, resource.id)
	if b.method == http.MethodGet {
		if id == "" {
			return httpList(in, httpRows(rows))
		}
		if existing := obj(rows, id); existing != nil {
			return existing, nil
		}
		return nil, notFound("Invalid %s identifier specified", resource.label)
	}
	if b.op == "CreateDeployment" {
		return s.httpCreateDeployment(api, in)
	}
	var changed doc
	wasAutoDeploy := boolean(obj(rows, id), "autoDeploy")
	switch b.method {
	case http.MethodPost:
		if resource.id != "stageName" {
			var err error
			id, err = s.newID()
			if err != nil {
				return nil, err
			}
		}
		if rows[id] != nil {
			return nil, conflict("The %s already exists", resource.label)
		}
		changed = httpFields(in, b.outputs)
		changed[resource.id] = id
		httpChildDefaults(changed, resource, s.now().Format(httpDateFormat))
		if resource.id == "integrationId" && str(api, "protocolType") == "WEBSOCKET" && in["timeoutInMillis"] == nil {
			changed["timeoutInMillis"] = 29000
		}
	case http.MethodPatch:
		changed = obj(rows, id)
		if changed == nil {
			return nil, notFound("Invalid %s identifier specified", resource.label)
		}
		maps.Copy(changed, httpFields(in, b.outputs))
	case http.MethodDelete:
		changed = obj(rows, id)
		if changed == nil {
			return nil, notFound("Invalid %s identifier specified", resource.label)
		}
		switch b.op {
		case "DeleteAccessLogSettings":
			delete(changed, "accessLogSettings")
		case "DeleteRouteSettings":
			delete(obj(changed, "routeSettings"), str(in, "routeKey"))
		case "DeleteRouteRequestParameter":
			delete(obj(changed, "requestParameters"), str(in, "requestParameterKey"))
		case "ResetAuthorizersCache":
			s.httpAuth.forgetAPI(str(api, "apiId") + "|" + id)
		default:
			if b.op == "DeleteDeployment" && slices.ContainsFunc(httpRows(obj(api, "_stages")), func(stage doc) bool { return str(stage, "deploymentId") == id }) {
				return nil, conflict("Deployment is associated with a stage")
			}
			if b.op == "DeleteIntegration" && slices.ContainsFunc(httpRows(obj(api, "_routes")), func(route doc) bool { return str(route, "target") == "integrations/"+id }) {
				return nil, conflict("Integration is associated with a route")
			}
			if b.op == "DeleteAuthorizer" && slices.ContainsFunc(httpRows(obj(api, "_routes")), func(route doc) bool { return str(route, "authorizerId") == id }) {
				return nil, conflict("Authorizer is associated with a route")
			}
			delete(rows, id)
		}
	}
	if b.method != http.MethodDelete {
		if err := validateHTTPChild(api, resource, changed, in); err != nil {
			return nil, err
		}
		rows[id] = changed
	}
	switch parts[4] {
	case "routes", "integrations", "authorizers":
		if err := s.httpAutoDeploy(api); err != nil {
			return nil, err
		}
	case "stages":
		if b.method != http.MethodDelete {
			changed["lastUpdatedDate"] = s.now().Format(httpDateFormat)
			if boolean(changed, "autoDeploy") && !wasAutoDeploy {
				if err := s.httpDeployStage(api, changed); err != nil {
					return nil, err
				}
			}
		}
	}
	return changed, nil
}

func httpChildDefaults(d doc, resource httpResource, now string) {
	var defaults doc
	switch resource.id {
	case "stageName":
		defaults = doc{"autoDeploy": false, "apiGatewayManaged": false, "createdDate": now, "tags": doc{},
			"defaultRouteSettings": doc{"detailedMetricsEnabled": false}}
	case "routeId":
		defaults = doc{"apiKeyRequired": false, "apiGatewayManaged": false, "authorizationType": "NONE"}
	case "integrationId":
		defaults = doc{"apiGatewayManaged": false, "connectionType": "INTERNET", "timeoutInMillis": 30000}
	case "authorizerId":
		if str(d, "authorizerType") == "REQUEST" {
			defaults = doc{"authorizerResultTtlInSeconds": 300, "enableSimpleResponses": false}
		}
	case "apiMappingId":
		defaults = doc{"apiMappingKey": ""}
	}
	for k, v := range defaults {
		if _, ok := d[k]; !ok {
			d[k] = v
		}
	}
}

var httpStageName = regexp.MustCompile(`^([A-Za-z0-9_-]{1,128}|\$default)$`)

func validateHTTPChild(api doc, resource httpResource, d, in doc) error {
	switch resource.id {
	case "routeId":
		key := str(d, "routeKey")
		websocket := str(api, "protocolType") == "WEBSOCKET"
		if websocket && !validWSRouteKey(key) || !websocket && !validHTTPRouteKey(key) {
			return badRequest("Invalid route key: %s", key)
		}
		if expr := str(d, "routeResponseSelectionExpression"); expr != "" && (!websocket || expr != "$default") {
			return badRequest("Invalid route response selection expression: %s. WebSocket routes accept $default.", expr)
		}
		for _, candidate := range httpRows(obj(api, "_routes")) {
			if str(candidate, "routeId") != str(d, "routeId") && str(candidate, "routeKey") == key {
				return conflict("Route with key %s already exists for this API", key)
			}
		}
		if target := str(d, "target"); target != "" {
			id, ok := strings.CutPrefix(target, "integrations/")
			if !ok || obj(obj(api, "_integrations"), id) == nil {
				return badRequest("Invalid integration identifier specified")
			}
		}
		switch str(d, "authorizationType") {
		case "NONE", "AWS_IAM":
		case "JWT", "CUSTOM":
			expected := "JWT"
			if str(d, "authorizationType") == "CUSTOM" {
				expected = "REQUEST"
			}
			if auth := obj(obj(api, "_authorizers"), str(d, "authorizerId")); str(auth, "authorizerType") != expected {
				return badRequest("Invalid authorizer ID specified")
			}
		default:
			return badRequest("Invalid authorization type")
		}
	case "integrationId":
		if str(api, "protocolType") == "WEBSOCKET" {
			return validateWSIntegration(d)
		}
		return validateHTTPIntegration(d)
	case "stageName":
		if !httpStageName.MatchString(str(d, "stageName")) {
			return badRequest("Invalid stage name")
		}
		if id := str(in, "deploymentId"); id != "" {
			if boolean(d, "autoDeploy") {
				return badRequest("Deployment ID cannot be specified when AutoDeploy is enabled")
			}
			if obj(obj(api, "_deployments"), id) == nil {
				return notFound("Invalid deployment identifier specified")
			}
		}
	case "authorizerId":
		if str(api, "protocolType") == "WEBSOCKET" {
			return validateWSAuthorizer(d)
		}
		return validateHTTPAuthorizer(d)
	}
	return nil
}

func protocolName(api doc) string {
	if str(api, "protocolType") == "WEBSOCKET" {
		return "WebSocket"
	}
	return "HTTP"
}

// validRouteSelection checks a route selection expression for the API's protocol.
func validRouteSelection(api doc, expr string) bool {
	if str(api, "protocolType") == "WEBSOCKET" {
		return validWSRouteSelection(expr)
	}
	return validHTTPRouteSelection(expr)
}

var wsIntegrationTypes = map[string]bool{"AWS": true, "AWS_PROXY": true, "HTTP": true, "HTTP_PROXY": true, "MOCK": true}

// validateWSIntegration checks an integration of a WebSocket API.
func validateWSIntegration(d doc) error {
	typ := str(d, "integrationType")
	if !wsIntegrationTypes[typ] {
		return badRequest("Invalid integration type for WebSocket API. Valid types are AWS, AWS_PROXY, HTTP, HTTP_PROXY and MOCK.")
	}
	if timeout := num(d, "timeoutInMillis"); d["timeoutInMillis"] != nil && (timeout < 50 || timeout > 29000) {
		return badRequest("TimeoutInMillis must be between 50 and 29000")
	}
	if typ != "MOCK" && str(d, "integrationUri") == "" {
		return badRequest("Invalid integration URI: %s integrations need one.", typ)
	}
	if strings.HasPrefix(typ, "HTTP") && !strings.HasPrefix(str(d, "integrationUri"), "http") {
		return badRequest("Invalid HTTP endpoint specified for URI")
	}
	if (typ == "AWS_PROXY") && httpLambdaARN(str(d, "integrationUri")) == "" {
		return badRequest("Invalid Lambda function URI")
	}
	if str(d, "connectionType") == "VPC_LINK" && str(d, "connectionId") == "" {
		return badRequest("A VPC_LINK integration needs a connection ID.")
	}
	return nil
}

// validateWSAuthorizer checks an authorizer of a WebSocket API: REQUEST
// authorizers only, with identity sources from the route's request.
func validateWSAuthorizer(auth doc) error {
	if str(auth, "authorizerType") != "REQUEST" {
		return badRequest("WebSocket APIs support REQUEST authorizers.")
	}
	if httpLambdaARN(str(auth, "authorizerUri")) == "" {
		return badRequest("Invalid authorizer URI")
	}
	for _, source := range strList(auth, "identitySource") {
		if !strings.HasPrefix(source, "route.request.header.") && !strings.HasPrefix(source, "route.request.querystring.") {
			return badRequest("Invalid identity source %q: use route.request.header.NAME or route.request.querystring.NAME.", source)
		}
	}
	return nil
}

func validateHTTPIntegration(d doc) error {
	version := str(d, "payloadFormatVersion")
	if version != "1.0" && version != "2.0" {
		return badRequest("Invalid payload format version specified. Valid values are 1.0 and 2.0")
	}
	if timeout := num(d, "timeoutInMillis"); d["timeoutInMillis"] != nil && (timeout < 50 || timeout > 30000) {
		return badRequest("TimeoutInMillis must be between 50 and 30000")
	}
	uri := str(d, "integrationUri")
	switch str(d, "integrationType") {
	case "HTTP_PROXY":
		if version != "1.0" {
			return badRequest("HTTP_PROXY integrations require payload format version 1.0")
		}
		if str(d, "connectionType") == "VPC_LINK" {
			return nil
		}
		u, err := url.Parse(uri)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return badRequest("Invalid HTTP endpoint specified for URI")
		}
	case "AWS_PROXY":
		if subtype := str(d, "integrationSubtype"); subtype != "" {
			if version != "1.0" {
				return badRequest("AWS service integrations require payload format version 1.0")
			}
		} else if httpLambdaARN(uri) == "" {
			return badRequest("Invalid Lambda function URI")
		}
	default:
		return badRequest("Invalid integration type for HTTP API")
	}
	return nil
}

func httpLambdaARN(uri string) string {
	if arn := lambdaARNFromURI(uri); arn != "" {
		return arn
	}
	if strings.HasPrefix(uri, "arn:") && strings.Contains(uri, ":lambda:") && strings.Contains(uri, ":function:") {
		return uri
	}
	return ""
}

func (s *Service) httpDeployment(api doc, description string, automatic bool) (doc, error) {
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	snapshot := httpFields(api, "corsConfiguration disableExecuteApiEndpoint protocolType routeSelectionExpression _routes _integrations _authorizers")
	d := doc{"deploymentId": id, "deploymentStatus": "DEPLOYED", "autoDeployed": automatic,
		"createdDate": s.now().Format(httpDateFormat), "_snapshot": clone(snapshot)}
	if description != "" {
		d["description"] = description
	}
	ensure(api, "_deployments")[id] = d
	return d, nil
}

func (s *Service) httpCreateDeployment(api, in doc) (doc, error) {
	if len(obj(api, "_routes")) == 0 {
		return nil, badRequest("Unable to deploy API because no routes exist in this API")
	}
	var stage doc
	if name := str(in, "stageName"); name != "" {
		stage = obj(obj(api, "_stages"), name)
		if stage == nil {
			return nil, notFound("Invalid stage identifier specified")
		}
		if boolean(stage, "autoDeploy") {
			return nil, badRequest("Cannot deploy to a stage with AutoDeploy enabled")
		}
	}
	d, err := s.httpDeployment(api, str(in, "description"), false)
	if err == nil && stage != nil {
		stage["deploymentId"] = d["deploymentId"]
		stage["lastUpdatedDate"] = s.now().Format(httpDateFormat)
	}
	return d, err
}

func (s *Service) httpDeployStage(api, stage doc) error {
	d, err := s.httpDeployment(api, "", true)
	if err != nil {
		return err
	}
	applyHTTPDeployment(stage, d)
	return nil
}

func applyHTTPDeployment(stage, deployment doc) {
	stage["deploymentId"] = deployment["deploymentId"]
	stage["lastUpdatedDate"] = deployment["createdDate"]
	stage["lastDeploymentStatusMessage"] = "Successfully deployed stage with deployment ID " + str(deployment, "deploymentId")
}

func (s *Service) httpAutoDeploy(api doc) error {
	var deployment doc
	for _, raw := range obj(api, "_stages") {
		stage, _ := raw.(doc)
		if !boolean(stage, "autoDeploy") {
			continue
		}
		if deployment == nil {
			var err error
			deployment, err = s.httpDeployment(api, "", true)
			if err != nil {
				return err
			}
		}
		applyHTTPDeployment(stage, deployment)
	}
	return nil
}

func (s *Service) httpRegional(st store, b httpBinding, in doc) (doc, error) {
	parts := strings.Split(b.path, "/")
	kind, idField := "httpdomain", "domainName"
	if parts[2] == "vpclinks" {
		kind, idField = "httpvpclink", "vpcLinkId"
	}
	id := str(in, idField)
	if b.method == http.MethodGet && len(parts) == 3 {
		rows, err := st.list(kind, "")
		if err != nil {
			return nil, err
		}
		for i, row := range rows {
			rows[i] = public(row)
		}
		return httpList(in, rows)
	}
	d, err := st.get(kind, "", id)
	if err != nil && !errors.Is(err, errMissing) {
		return nil, err
	}
	if len(parts) >= 5 {
		if d == nil {
			return nil, notFound("Invalid domain name identifier specified")
		}
		if b.method == http.MethodPost || b.method == http.MethodPatch {
			mapping := maps.Clone(obj(obj(d, "_apimappings"), str(in, "apiMappingId")))
			if mapping == nil {
				mapping = doc{}
			}
			maps.Copy(mapping, in)
			api, err := st.get(httpAPIKind, "", str(mapping, "apiId"))
			if err != nil || obj(obj(api, "_stages"), str(mapping, "stage")) == nil {
				return nil, badRequest("Invalid API or stage identifier specified")
			}
			for _, other := range httpRows(obj(d, "_apimappings")) {
				if str(other, "apiMappingId") != str(mapping, "apiMappingId") && str(other, "apiMappingKey") == str(mapping, "apiMappingKey") {
					return nil, conflict("API mapping key already exists")
				}
			}
		}
		out, err := s.httpChild(d, b, in)
		if err != nil || b.method == http.MethodGet {
			return out, err
		}
		return out, st.put(kind, "", id, d)
	}
	if b.method == http.MethodPost {
		if d != nil {
			return nil, conflict("The domain name already exists")
		}
		d = httpFields(in, b.outputs)
		defer s.domains.invalidate()
		if kind == "httpvpclink" {
			id, err = s.newID()
			if err != nil {
				return nil, err
			}
			d[idField], d["vpcLinkStatus"], d["vpcLinkVersion"], d["createdDate"] = id, "AVAILABLE", "V2", s.now().Format(httpDateFormat)
		} else {
			hostID, err := s.newID()
			if err != nil {
				return nil, err
			}
			d["_regionalDomainName"] = "d-" + hostID + ".execute-api." + st.region + ".amazonaws.com"
			d["domainNameArn"] = "arn:aws:apigateway:" + st.region + "::/domainnames/" + id
			httpDomainEndpoint(d)
		}
		d["tags"] = ensure(d, "tags")
		return d, st.put(kind, "", id, d)
	}
	if d == nil {
		return nil, notFound("Invalid %s identifier specified", idField)
	}
	switch b.method {
	case http.MethodDelete:
		defer s.domains.invalidate()
		return nil, st.del(kind, "", id)
	case http.MethodPatch:
		maps.Copy(d, httpFields(in, b.outputs))
		if kind == "httpdomain" {
			httpDomainEndpoint(d)
		}
		return d, st.put(kind, "", id, d)
	default:
		return d, nil
	}
}

func httpDomainEndpoint(domain doc) {
	configs, _ := domain["domainNameConfigurations"].([]any)
	for _, item := range configs {
		if config, ok := item.(doc); ok {
			config["apiGatewayDomainName"] = domain["_regionalDomainName"]
			config["hostedZoneId"] = "Z1UJRXOUMOOFQ8"
			config["domainNameStatus"] = "AVAILABLE"
		}
	}
}

func (s *Service) httpTags(st store, op string, in doc) (doc, error) {
	arn := strings.SplitN(str(in, "resourceArn"), ":", 6)
	if len(arn) != 6 || arn[2] != "apigateway" || arn[3] != st.region {
		return nil, badRequest("Invalid resource ARN")
	}
	path := strings.Split(strings.Trim(arn[5], "/"), "/")
	if len(path) < 2 {
		return nil, badRequest("Invalid resource ARN")
	}
	kind := map[string]string{"apis": httpAPIKind, "domainnames": "httpdomain", "vpclinks": "httpvpclink"}[path[0]]
	if kind == "" {
		return nil, badRequest("Invalid resource ARN")
	}
	resource, err := st.get(kind, "", path[1])
	if errors.Is(err, errMissing) {
		return nil, notFound("Resource not found")
	}
	if err != nil {
		return nil, err
	}
	target := resource
	if len(path) == 4 && kind == httpAPIKind && path[2] == "stages" {
		target = obj(obj(resource, "_stages"), path[3])
	} else if len(path) != 2 {
		return nil, badRequest("Invalid resource ARN")
	}
	if target == nil {
		return nil, notFound("Resource not found")
	}
	tags := ensure(target, "tags")
	switch op {
	case "TagResource":
		maps.Copy(tags, obj(in, "tags"))
	case "UntagResource":
		for _, key := range strList(in, "tagKeys") {
			delete(tags, key)
		}
	default:
		return doc{"tags": tags}, nil
	}
	return nil, st.put(kind, "", path[1], resource)
}

func httpMethodARN(loc location, apiID, stage, method, path string) string {
	return fmt.Sprintf("arn:aws:execute-api:%s:%s:%s/%s/%s/%s", loc.region, loc.account, apiID, stage, method, strings.TrimPrefix(path, "/"))
}

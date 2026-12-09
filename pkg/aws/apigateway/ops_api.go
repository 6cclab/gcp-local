package apigateway

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// opFunc is one operation: the account's store, the caller and the input.
type opFunc func(s *Service, c protocol.Caller, st store, in doc) (doc, error)

var ops = map[string]opFunc{}

func init() {
	for name, f := range map[string]opFunc{
		"CreateRestApi": createRestApi, "ImportRestApi": importRestApi, "PutRestApi": putRestApi,
		"GetRestApi": getRestApi, "GetRestApis": getRestApis, "UpdateRestApi": updateRestApi, "DeleteRestApi": deleteRestApi,
		"GetResources": getResources, "GetResource": getResource, "CreateResource": createResource,
		"UpdateResource": updateResource, "DeleteResource": deleteResource,
		"PutMethod": putMethod, "GetMethod": getMethod, "UpdateMethod": updateMethod, "DeleteMethod": deleteMethod,
		"PutMethodResponse": putMethodResponse, "GetMethodResponse": getMethodResponse,
		"UpdateMethodResponse": updateMethodResponse, "DeleteMethodResponse": deleteMethodResponse,
		"PutIntegration": putIntegration, "GetIntegration": getIntegration,
		"UpdateIntegration": updateIntegration, "DeleteIntegration": deleteIntegration,
		"PutIntegrationResponse": putIntegrationResponse, "GetIntegrationResponse": getIntegrationResponse,
		"UpdateIntegrationResponse": updateIntegrationResponse, "DeleteIntegrationResponse": deleteIntegrationResponse,
	} {
		ops[name] = f
	}
}

// call runs one operation. Control-plane calls run one at a time: each
// reads a REST API's document, changes it and writes it back.
func (s *Service) call(ctx context.Context, op string, in doc) (doc, error) {
	f, ok := ops[op]
	if !ok {
		return nil, apiError(501, "NotImplementedException", "aws-local doesn't emulate API Gateway %s.", op)
	}
	c := protocol.CallerFrom(ctx)
	st, err := s.store(c)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return f(s, c, st, in)
}

// ---- REST APIs ----

func (s *Service) loadAPI(c protocol.Caller, st store, id string) (doc, error) {
	api, err := st.get("restapi", "", id)
	if err == errMissing {
		return nil, notFound("Invalid REST API identifier specified %s:%s", c.Account, id)
	}
	return api, err
}

func (s *Service) saveAPI(st store, api doc) error { return st.put("restapi", "", str(api, "id"), api) }

func apiARN(c protocol.Caller, path string) string {
	return "arn:aws:apigateway:" + c.Region + "::" + path
}

func apiOutput(api doc) doc {
	out := public(api)
	return out
}

var endpointTypes = map[string]bool{"EDGE": true, "REGIONAL": true, "PRIVATE": true}

func checkEndpointConfig(cfg doc) error {
	for _, t := range strList(cfg, "types") {
		if !endpointTypes[t] {
			return badRequest("Endpoint type %s isn't valid. Valid types are EDGE, REGIONAL and PRIVATE.", t)
		}
	}
	return nil
}

func createRestApi(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	name := str(in, "name")
	if name == "" {
		return nil, badRequest("Name is required.")
	}
	if src := str(in, "cloneFrom"); src != "" {
		return nil, badRequest("aws-local doesn't clone REST APIs: create the API from its OpenAPI document instead.")
	}
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	api := doc{"id": id, "name": name, "createdDate": epoch(s.now()), "apiKeySource": "HEADER",
		"endpointConfiguration": doc{"types": []any{"EDGE"}}, "disableExecuteApiEndpoint": false, "apiStatus": "AVAILABLE"}
	for _, k := range []string{"description", "version", "policy", "tags", "minimumCompressionSize", "disableExecuteApiEndpoint"} {
		if v, ok := in[k]; ok {
			api[k] = v
		}
	}
	if v, ok := in["binaryMediaTypes"]; ok {
		api["binaryMediaTypes"] = v
	}
	if v := str(in, "apiKeySource"); v != "" {
		if v != "HEADER" && v != "AUTHORIZER" {
			return nil, badRequest("API key source %s isn't valid. Valid sources are HEADER and AUTHORIZER.", v)
		}
		api["apiKeySource"] = v
	}
	if cfg := obj(in, "endpointConfiguration"); cfg != nil {
		if err := checkEndpointConfig(cfg); err != nil {
			return nil, err
		}
		if len(strList(cfg, "types")) > 0 {
			api["endpointConfiguration"] = cfg
		}
	}
	root, err := s.newID()
	if err != nil {
		return nil, err
	}
	api["rootResourceId"] = root
	api["_resources"] = doc{root: doc{"id": root, "path": "/"}}
	if err := s.saveAPI(st, api); err != nil {
		return nil, err
	}
	return apiOutput(api), nil
}

func getRestApi(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	return apiOutput(api), nil
}

func getRestApis(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	all, err := st.list("restapi", "")
	if err != nil {
		return nil, err
	}
	items := make([]doc, len(all))
	for i, a := range all {
		items[i] = apiOutput(a)
	}
	return listOutput(in, items)
}

var restApiPatch = patchSpec{
	Fields: map[string]bool{"name": true, "description": true, "version": true, "binaryMediaTypes": true,
		"minimumCompressionSize": true, "apiKeySource": true, "endpointConfiguration": true, "policy": true,
		"disableExecuteApiEndpoint": true},
	Types: map[string]string{"minimumCompressionSize": "int", "disableExecuteApiEndpoint": "bool"},
}

func updateRestApi(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(api, ops, restApiPatch); err != nil {
		return nil, err
	}
	if v := str(api, "apiKeySource"); v != "HEADER" && v != "AUTHORIZER" {
		return nil, badRequest("API key source %s isn't valid. Valid sources are HEADER and AUTHORIZER.", v)
	}
	if err := checkEndpointConfig(obj(api, "endpointConfiguration")); err != nil {
		return nil, err
	}
	return apiOutput(api), s.saveAPI(st, api)
}

func deleteRestApi(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	id := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, id); err != nil {
		return nil, err
	}
	if err := st.del("restapi", "", id); err != nil {
		return nil, err
	}
	s.forgetAPI(id)
	return nil, st.deleteOwner(id)
}

// forgetAPI drops what the service cached about a deleted API.
func (s *Service) forgetAPI(id string) {
	s.locs.Delete(id)
	s.compile.Range(func(k, _ any) bool {
		if strings.Contains(k.(string), "/"+id+"/") {
			s.compile.Delete(k)
		}
		return true
	})
	s.auth.forgetAPI(id)
}

// ---- resources ----

func resources(api doc) doc { return ensure(api, "_resources") }

func (s *Service) loadResource(api doc, id string) (doc, error) {
	r := obj(resources(api), id)
	if r == nil {
		return nil, notFound("Invalid Resource identifier specified")
	}
	return r, nil
}

// resourceOutput is a resource as GetResource returns it: methods as empty
// summaries, or in full with embed=methods.
func resourceOutput(r doc, embed bool) doc {
	out := doc{}
	for k, v := range r {
		if k != "resourceMethods" {
			out[k] = v
		}
	}
	if methods := obj(r, "resourceMethods"); len(methods) > 0 {
		summary := doc{}
		for name, m := range methods {
			if embed {
				summary[name] = methodOutput(m.(map[string]any))
			} else {
				summary[name] = doc{}
			}
		}
		out["resourceMethods"] = summary
	}
	return out
}

func wantsEmbed(in doc, what string) bool {
	for _, e := range strList(in, "embed") {
		if e == what {
			return true
		}
	}
	return false
}

func getResources(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	var items []doc
	for _, r := range resources(api) {
		items = append(items, resourceOutput(r.(map[string]any), wantsEmbed(in, "methods")))
	}
	sort.Slice(items, func(i, j int) bool { return str(items[i], "path") < str(items[j], "path") })
	return listOutput(in, items)
}

func getResource(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	r, err := s.loadResource(api, str(in, "resourceId"))
	if err != nil {
		return nil, err
	}
	return resourceOutput(r, wantsEmbed(in, "methods")), nil
}

var pathPartPattern = regexp.MustCompile(`^([a-zA-Z0-9._:-]+|\{[a-zA-Z0-9._:-]+\+?\})$`)

func childOf(api doc, parentID, part, except string) (doc, bool) {
	for id, r := range resources(api) {
		r := r.(map[string]any)
		if str(r, "parentId") == parentID && id != except && str(r, "pathPart") == part {
			return r, true
		}
	}
	return nil, false
}

func checkSiblings(api doc, parentID, part, except string) error {
	if _, dup := childOf(api, parentID, part, except); dup {
		return conflict("Another resource with the same parent already has this name: %s", part)
	}
	if strings.HasPrefix(part, "{") {
		for id, r := range resources(api) {
			r := r.(map[string]any)
			other := str(r, "pathPart")
			if str(r, "parentId") == parentID && id != except && strings.HasPrefix(other, "{") && other != part {
				return conflict("A sibling (%s) of this resource already has a variable path part -- only one is allowed", other)
			}
		}
	}
	return nil
}

func createResource(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	parent, err := s.loadResource(api, str(in, "parentId"))
	if err != nil {
		return nil, err
	}
	part := str(in, "pathPart")
	if part == "" || !pathPartPattern.MatchString(part) {
		return nil, badRequest("Invalid path part specified: %q. A path part is letters, digits and ._:- characters, or a {variable} or {proxy+}.", part)
	}
	if strings.HasSuffix(str(parent, "pathPart"), "+}") {
		return nil, badRequest("Cannot create a resource under a greedy path variable.")
	}
	if err := checkSiblings(api, str(parent, "id"), part, ""); err != nil {
		return nil, err
	}
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	r := doc{"id": id, "parentId": str(parent, "id"), "pathPart": part}
	resources(api)[id] = r
	recomputePaths(api)
	if err := s.saveAPI(st, api); err != nil {
		return nil, err
	}
	return resourceOutput(r, false), nil
}

// recomputePaths sets every resource's path from its parents' path parts.
func recomputePaths(api doc) {
	all := resources(api)
	var path func(r doc, depth int) string
	path = func(r doc, depth int) string {
		parent := obj(all, str(r, "parentId"))
		if parent == nil || depth > 256 {
			return "/"
		}
		base := path(parent, depth+1)
		if base == "/" {
			return "/" + str(r, "pathPart")
		}
		return base + "/" + str(r, "pathPart")
	}
	for _, r := range all {
		r := r.(map[string]any)
		r["path"] = path(r, 0)
	}
}

func updateResource(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	r, err := s.loadResource(api, str(in, "resourceId"))
	if err != nil {
		return nil, err
	}
	if str(r, "parentId") == "" {
		return nil, badRequest("The root resource can't be changed.")
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(r, ops, patchSpec{Fields: map[string]bool{"pathPart": true, "parentId": true}}); err != nil {
		return nil, err
	}
	if _, err := s.loadResource(api, str(r, "parentId")); err != nil {
		return nil, err
	}
	if err := checkSiblings(api, str(r, "parentId"), str(r, "pathPart"), str(r, "id")); err != nil {
		return nil, err
	}
	recomputePaths(api)
	if err := s.saveAPI(st, api); err != nil {
		return nil, err
	}
	return resourceOutput(r, false), nil
}

func deleteResource(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	r, err := s.loadResource(api, str(in, "resourceId"))
	if err != nil {
		return nil, err
	}
	if str(r, "parentId") == "" {
		return nil, badRequest("The root resource can't be deleted.")
	}
	all := resources(api)
	doomed := map[string]bool{str(r, "id"): true}
	for changed := true; changed; {
		changed = false
		for id, x := range all {
			if !doomed[id] && doomed[str(x.(map[string]any), "parentId")] {
				doomed[id] = true
				changed = true
			}
		}
	}
	for id := range doomed {
		delete(all, id)
	}
	return nil, s.saveAPI(st, api)
}

// ---- methods ----

var httpMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "DELETE": true, "PATCH": true, "HEAD": true, "OPTIONS": true, "ANY": true}

func methodsOf(r doc) doc { return ensure(r, "resourceMethods") }

func (s *Service) loadMethod(api doc, in doc) (resource, method doc, err error) {
	resource, err = s.loadResource(api, str(in, "resourceId"))
	if err != nil {
		return nil, nil, err
	}
	method = obj(methodsOf(resource), strings.ToUpper(str(in, "httpMethod")))
	if method == nil {
		return resource, nil, notFound("Invalid Method identifier specified")
	}
	return resource, method, nil
}

// methodOutput is a method as GetMethod returns it, with its integration
// and the integration's responses.
func methodOutput(m doc) doc { return clone(m) }

func putMethod(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	r, err := s.loadResource(api, str(in, "resourceId"))
	if err != nil {
		return nil, err
	}
	name := strings.ToUpper(str(in, "httpMethod"))
	if !httpMethods[name] {
		return nil, badRequest("Invalid HttpMethod specified: %s. Valid methods are GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS and ANY.", str(in, "httpMethod"))
	}
	if obj(methodsOf(r), name) != nil {
		return nil, conflict("Method already exists for this resource")
	}
	m := doc{"httpMethod": name, "authorizationType": str(in, "authorizationType"), "apiKeyRequired": boolean(in, "apiKeyRequired")}
	for _, k := range []string{"authorizerId", "requestParameters", "requestModels", "requestValidatorId", "operationName", "authorizationScopes"} {
		if v, ok := in[k]; ok && v != nil {
			m[k] = v
		}
	}
	if err := checkMethod(api, m); err != nil {
		return nil, err
	}
	methodsOf(r)[name] = m
	if err := s.saveAPI(st, api); err != nil {
		return nil, err
	}
	return methodOutput(m), nil
}

func checkMethod(api doc, m doc) error {
	switch t := str(m, "authorizationType"); t {
	case "NONE", "AWS_IAM":
	case "CUSTOM", "COGNITO_USER_POOLS":
		if obj(ensure(api, "_authorizers"), str(m, "authorizerId")) == nil {
			return badRequest("Invalid authorizer ID specified. Setting the authorization type to CUSTOM or COGNITO_USER_POOLS requires a valid authorizer.")
		}
	case "":
		return badRequest("Authorization type is required.")
	default:
		return badRequest("Invalid authorization type specified: %s. Valid types are NONE, AWS_IAM, CUSTOM and COGNITO_USER_POOLS.", t)
	}
	if id := str(m, "requestValidatorId"); id != "" && obj(ensure(api, "_validators"), id) == nil {
		return badRequest("Invalid Request Validator identifier specified")
	}
	return nil
}

func getMethod(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, m, err := s.loadMethod(api, in)
	if err != nil {
		return nil, err
	}
	return methodOutput(m), nil
}

var methodPatch = patchSpec{
	Fields: map[string]bool{"authorizationType": true, "authorizerId": true, "apiKeyRequired": true, "requestParameters": true,
		"requestModels": true, "requestValidatorId": true, "operationName": true, "authorizationScopes": true},
	Types:    map[string]string{"apiKeyRequired": "bool"},
	MapTypes: map[string]string{"requestParameters": "bool"},
}

func updateMethod(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, m, err := s.loadMethod(api, in)
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(m, ops, methodPatch); err != nil {
		return nil, err
	}
	if err := checkMethod(api, m); err != nil {
		return nil, err
	}
	return methodOutput(m), s.saveAPI(st, api)
}

func deleteMethod(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	r, _, err := s.loadMethod(api, in)
	if err != nil {
		return nil, err
	}
	delete(methodsOf(r), strings.ToUpper(str(in, "httpMethod")))
	return nil, s.saveAPI(st, api)
}

// ---- method responses ----

func putMethodResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, m, err := s.loadMethod(api, in)
	if err != nil {
		return nil, err
	}
	code := str(in, "statusCode")
	responses := ensure(m, "methodResponses")
	if responses[code] != nil {
		return nil, conflict("Response already exists for this resource")
	}
	resp := doc{"statusCode": code}
	for _, k := range []string{"responseParameters", "responseModels"} {
		if v, ok := in[k]; ok && v != nil {
			resp[k] = v
		}
	}
	responses[code] = resp
	return clone(resp), s.saveAPI(st, api)
}

func (s *Service) loadMethodResponse(api, in doc) (doc, doc, error) {
	_, m, err := s.loadMethod(api, in)
	if err != nil {
		return nil, nil, err
	}
	resp := obj(obj(m, "methodResponses"), str(in, "statusCode"))
	if resp == nil {
		return m, nil, notFound("Invalid Response status code specified")
	}
	return m, resp, nil
}

func getMethodResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, resp, err := s.loadMethodResponse(api, in)
	if err != nil {
		return nil, err
	}
	return clone(resp), nil
}

func updateMethodResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, resp, err := s.loadMethodResponse(api, in)
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	spec := patchSpec{Fields: map[string]bool{"responseParameters": true, "responseModels": true}, MapTypes: map[string]string{"responseParameters": "bool"}}
	if err := applyPatch(resp, ops, spec); err != nil {
		return nil, err
	}
	return clone(resp), s.saveAPI(st, api)
}

func deleteMethodResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	m, _, err := s.loadMethodResponse(api, in)
	if err != nil {
		return nil, err
	}
	delete(obj(m, "methodResponses"), str(in, "statusCode"))
	return nil, s.saveAPI(st, api)
}

// ---- integrations ----

var integrationTypes = map[string]bool{"MOCK": true, "HTTP": true, "HTTP_PROXY": true, "AWS": true, "AWS_PROXY": true}

func putIntegration(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	r, m, err := s.loadMethod(api, in)
	if err != nil {
		return nil, err
	}
	typ := str(in, "type")
	if !integrationTypes[typ] {
		return nil, badRequest("Invalid integration type specified: %q. Valid types are MOCK, HTTP, HTTP_PROXY, AWS and AWS_PROXY.", typ)
	}
	i := doc{"type": typ, "passthroughBehavior": "WHEN_NO_MATCH", "timeoutInMillis": float64(29000),
		"cacheNamespace": str(r, "id"), "cacheKeyParameters": []any{}}
	if typ != "MOCK" {
		i["connectionType"] = "INTERNET"
		if str(in, "uri") == "" {
			return nil, badRequest("Invalid integration URI specified: an %s integration needs a URI.", typ)
		}
		if typ != "AWS_PROXY" && typ != "HTTP_PROXY" || str(in, "integrationHttpMethod") != "" {
			if str(in, "integrationHttpMethod") == "" {
				return nil, badRequest("Invalid HTTP method specified for integration: an %s integration needs an integration HTTP method.", typ)
			}
		}
	}
	if v := str(in, "integrationHttpMethod"); v != "" {
		i["httpMethod"] = v
	}
	for _, k := range []string{"uri", "credentials", "requestParameters", "requestTemplates", "passthroughBehavior", "cacheNamespace",
		"cacheKeyParameters", "contentHandling", "timeoutInMillis", "connectionType", "connectionId", "tlsConfig"} {
		if v, ok := in[k]; ok && v != nil && v != "" {
			i[k] = v
		}
	}
	if err := s.checkConnection(st, i); err != nil {
		return nil, err
	}
	if pb := str(i, "passthroughBehavior"); pb != "WHEN_NO_MATCH" && pb != "WHEN_NO_TEMPLATES" && pb != "NEVER" {
		return nil, badRequest("Invalid passthrough behavior specified: %s.", pb)
	}
	if old := obj(m, "methodIntegration"); old != nil && old["integrationResponses"] != nil {
		i["integrationResponses"] = old["integrationResponses"]
	}
	m["methodIntegration"] = i
	if err := s.saveAPI(st, api); err != nil {
		return nil, err
	}
	return clone(i), nil
}

// checkConnection checks an integration's connection: INTERNET, or a VPC
// link of the account for an HTTP integration.
func (s *Service) checkConnection(st store, i doc) error {
	switch str(i, "connectionType") {
	case "", "INTERNET":
		return nil
	case "VPC_LINK":
		if t := str(i, "type"); t != "HTTP" && t != "HTTP_PROXY" {
			return badRequest("Invalid connection type specified: a VPC link works with HTTP and HTTP_PROXY integrations.")
		}
		id := str(i, "connectionId")
		if id == "" {
			return badRequest("Invalid connection ID specified: a VPC_LINK integration needs the ID of a VPC link.")
		}
		if !strings.Contains(id, "$") {
			if _, err := s.loadVpcLink(st, id); err != nil {
				return badRequest("Invalid connection ID specified: there is no VPC link %s.", id)
			}
		}
		return nil
	}
	return badRequest("Invalid connection type specified: %s. Valid types are INTERNET and VPC_LINK.", str(i, "connectionType"))
}

func (s *Service) loadIntegration(api, in doc) (doc, doc, error) {
	_, m, err := s.loadMethod(api, in)
	if err != nil {
		return nil, nil, err
	}
	i := obj(m, "methodIntegration")
	if i == nil {
		return m, nil, notFound("Invalid Integration identifier specified")
	}
	return m, i, nil
}

func getIntegration(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, i, err := s.loadIntegration(api, in)
	if err != nil {
		return nil, err
	}
	return clone(i), nil
}

var integrationPatch = patchSpec{
	Fields: map[string]bool{"httpMethod": true, "uri": true, "requestParameters": true, "requestTemplates": true,
		"passthroughBehavior": true, "cacheNamespace": true, "cacheKeyParameters": true, "contentHandling": true,
		"timeoutInMillis": true, "credentials": true, "connectionType": true, "connectionId": true, "tlsConfig": true, "type": true},
	Types: map[string]string{"timeoutInMillis": "int", "insecureSkipVerification": "bool"},
}

func updateIntegration(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, i, err := s.loadIntegration(api, in)
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(i, ops, integrationPatch); err != nil {
		return nil, err
	}
	if !integrationTypes[str(i, "type")] {
		return nil, badRequest("Invalid integration type specified: %q.", str(i, "type"))
	}
	return clone(i), s.saveAPI(st, api)
}

func deleteIntegration(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	m, _, err := s.loadIntegration(api, in)
	if err != nil {
		return nil, err
	}
	delete(m, "methodIntegration")
	return nil, s.saveAPI(st, api)
}

// ---- integration responses ----

func putIntegrationResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, i, err := s.loadIntegration(api, in)
	if err != nil {
		return nil, err
	}
	code := str(in, "statusCode")
	responses := ensure(i, "integrationResponses")
	if responses[code] != nil {
		return nil, conflict("Response already exists for this resource")
	}
	resp := doc{"statusCode": code}
	for _, k := range []string{"selectionPattern", "responseParameters", "responseTemplates", "contentHandling"} {
		if v, ok := in[k]; ok && v != nil && v != "" {
			resp[k] = v
		}
	}
	if p := str(resp, "selectionPattern"); p != "" {
		if _, err := regexp.Compile(p); err != nil {
			return nil, badRequest("Invalid selection pattern specified: %v", err)
		}
	}
	responses[code] = resp
	return clone(resp), s.saveAPI(st, api)
}

func (s *Service) loadIntegrationResponse(api, in doc) (doc, doc, error) {
	_, i, err := s.loadIntegration(api, in)
	if err != nil {
		return nil, nil, err
	}
	resp := obj(obj(i, "integrationResponses"), str(in, "statusCode"))
	if resp == nil {
		return i, nil, notFound("Invalid Response status code specified")
	}
	return i, resp, nil
}

func getIntegrationResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, resp, err := s.loadIntegrationResponse(api, in)
	if err != nil {
		return nil, err
	}
	return clone(resp), nil
}

func updateIntegrationResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	_, resp, err := s.loadIntegrationResponse(api, in)
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	spec := patchSpec{Fields: map[string]bool{"selectionPattern": true, "responseParameters": true, "responseTemplates": true, "contentHandling": true}}
	if err := applyPatch(resp, ops, spec); err != nil {
		return nil, err
	}
	return clone(resp), s.saveAPI(st, api)
}

func deleteIntegrationResponse(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	i, _, err := s.loadIntegrationResponse(api, in)
	if err != nil {
		return nil, err
	}
	delete(obj(i, "integrationResponses"), str(in, "statusCode"))
	return nil, s.saveAPI(st, api)
}

var _ = fmt.Sprintf
var _ = awslocal.DefaultAccount

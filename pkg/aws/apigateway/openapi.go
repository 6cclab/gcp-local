package apigateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// parseOpenAPI reads an OpenAPI 3 or Swagger 2 document, as JSON or YAML.
func parseOpenAPI(body []byte) (doc, error) {
	var spec doc
	if err := json.Unmarshal(body, &spec); err != nil {
		var y any
		if yerr := yaml.Unmarshal(body, &y); yerr != nil {
			return nil, badRequest("Failed to parse the uploaded OpenAPI document: %v", err)
		}
		data, merr := json.Marshal(y)
		if merr != nil {
			return nil, badRequest("Failed to parse the uploaded OpenAPI document: %v", merr)
		}
		if err := json.Unmarshal(data, &spec); err != nil {
			return nil, badRequest("Failed to parse the uploaded OpenAPI document: %v", err)
		}
	}
	if spec == nil {
		return nil, badRequest("Failed to parse the uploaded OpenAPI document: it is empty.")
	}
	if v := str(spec, "swagger"); v != "" {
		if !strings.HasPrefix(v, "2") {
			return nil, badRequest("Unsupported Swagger version %q. Use Swagger 2.0 or OpenAPI 3.", v)
		}
	} else if v := str(spec, "openapi"); !strings.HasPrefix(v, "3") {
		return nil, badRequest("The uploaded document has no swagger: \"2.0\" or openapi: \"3.x\" version.")
	}
	return spec, nil
}

var openAPIMethods = map[string]string{"get": "GET", "put": "PUT", "post": "POST", "delete": "DELETE", "options": "OPTIONS",
	"head": "HEAD", "patch": "PATCH", "x-amazon-apigateway-any-method": "ANY"}

// importOpenAPI puts an OpenAPI document into api. Overwrite replaces the
// API's resources, models, authorizers, validators and gateway responses;
// merge keeps what the document doesn't name. It returns the document's
// title and the warnings API Gateway would report.
func importOpenAPI(api, spec doc, merge bool, newID func() (string, error)) (title string, warnings []string, err error) {
	if !merge {
		root := str(api, "rootResourceId")
		api["_resources"] = doc{root: doc{"id": root, "path": "/"}}
		for _, k := range []string{"_models", "_authorizers", "_validators", "_gwresponses"} {
			api[k] = doc{}
		}
	}
	title = str(obj(spec, "info"), "title")
	if v, ok := spec["x-amazon-apigateway-binary-media-types"]; ok {
		api["binaryMediaTypes"] = v
	}
	if v := str(spec, "x-amazon-apigateway-api-key-source"); v != "" {
		api["apiKeySource"] = v
	}
	if v, ok := spec["x-amazon-apigateway-minimum-compression-size"]; ok {
		api["minimumCompressionSize"] = v
	}
	if v, ok := spec["x-amazon-apigateway-policy"]; ok {
		if s, isStr := v.(string); isStr {
			api["policy"] = s
		} else {
			data, _ := json.Marshal(v)
			api["policy"] = string(data)
		}
	}
	if cfg := obj(spec, "x-amazon-apigateway-endpoint-configuration"); cfg != nil {
		if v, ok := cfg["disableExecuteApiEndpoint"]; ok {
			api["disableExecuteApiEndpoint"] = v
		}
	}

	models := doc{}
	if c := obj(spec, "components"); c != nil {
		models = obj(c, "schemas")
	}
	if d := obj(spec, "definitions"); d != nil {
		models = d
	}
	for _, name := range sortedKeys(models) {
		schema, _ := json.Marshal(models[name])
		ensure(api, "_models")[name] = doc{"id": mustID(newID), "name": name, "contentType": "application/json", "schema": string(schema)}
	}

	validators := obj(spec, "x-amazon-apigateway-request-validators")
	validatorIDs := map[string]string{}
	for _, name := range sortedKeys(validators) {
		v, _ := validators[name].(map[string]any)
		id := mustID(newID)
		ensure(api, "_validators")[id] = doc{"id": id, "name": name,
			"validateRequestBody": boolean(v, "validateRequestBody"), "validateRequestParameters": boolean(v, "validateRequestParameters")}
		validatorIDs[name] = id
	}

	schemes := obj(spec, "securityDefinitions")
	if c := obj(spec, "components"); c != nil && obj(c, "securitySchemes") != nil {
		schemes = obj(c, "securitySchemes")
	}
	authorizers := map[string]doc{}
	for _, name := range sortedKeys(schemes) {
		scheme, _ := schemes[name].(map[string]any)
		ext := obj(scheme, "x-amazon-apigateway-authorizer")
		if ext == nil {
			continue
		}
		a := doc{"id": mustID(newID), "name": name}
		switch strings.ToLower(str(ext, "type")) {
		case "token":
			a["type"] = "TOKEN"
		case "request":
			a["type"] = "REQUEST"
		case "cognito_user_pools":
			a["type"] = "COGNITO_USER_POOLS"
		default:
			warnings = append(warnings, fmt.Sprintf("The authorizer %s has an unknown type %q.", name, str(ext, "type")))
			continue
		}
		for _, k := range []string{"authorizerUri", "authorizerCredentials", "identityValidationExpression", "authorizerResultTtlInSeconds", "providerARNs"} {
			if v, ok := ext[k]; ok {
				a[k] = v
			}
		}
		switch {
		case str(ext, "identitySource") != "":
			a["identitySource"] = str(ext, "identitySource")
		case str(scheme, "in") == "header" && str(scheme, "name") != "":
			a["identitySource"] = "method.request.header." + str(scheme, "name")
		case str(a, "type") != "REQUEST":
			a["identitySource"] = "method.request.header.Authorization"
		}
		if _, ok := a["authorizerResultTtlInSeconds"]; !ok && a["type"] != "COGNITO_USER_POOLS" {
			a["authorizerResultTtlInSeconds"] = float64(300)
		}
		ensure(api, "_authorizers")[str(a, "id")] = a
		authorizers[name] = a
	}

	paths := obj(spec, "paths")
	pathKeys := sortedKeys(paths)
	sort.SliceStable(pathKeys, func(i, j int) bool { return len(pathKeys[i]) < len(pathKeys[j]) })
	for _, path := range pathKeys {
		item, _ := paths[path].(map[string]any)
		resource, err := ensureResourcePath(api, path, newID)
		if err != nil {
			return "", nil, err
		}
		shared, _ := item["parameters"].([]any)
		for key, name := range openAPIMethods {
			op, ok := item[key].(map[string]any)
			if !ok {
				continue
			}
			m := doc{"httpMethod": name, "authorizationType": "NONE", "apiKeyRequired": false}
			if id := str(op, "operationId"); id != "" {
				m["operationName"] = id
			}
			params := doc{}
			models := doc{}
			for _, raw := range append(append([]any{}, shared...), listOf(op["parameters"])...) {
				p, _ := resolveRef(spec, raw).(map[string]any)
				required := boolean(p, "required")
				switch str(p, "in") {
				case "query":
					params["method.request.querystring."+str(p, "name")] = required
				case "header":
					params["method.request.header."+str(p, "name")] = required
				case "path":
					params["method.request.path."+str(p, "name")] = true
				case "body":
					if ref := schemaName(obj(p, "schema")); ref != "" {
						models["application/json"] = ref
					}
				}
			}
			if body := obj(op, "requestBody"); body != nil {
				for mt, c := range obj(asDoc(resolveRef(spec, body)), "content") {
					if ref := schemaName(obj(c.(map[string]any), "schema")); ref != "" {
						models[mt] = ref
					}
				}
			}
			if len(params) > 0 {
				m["requestParameters"] = params
			}
			if len(models) > 0 {
				m["requestModels"] = models
			}
			security, ok := op["security"]
			if !ok {
				security = spec["security"]
			}
			for _, req := range listOf(security) {
				for scheme, scopes := range req.(map[string]any) {
					if a, ok := authorizers[scheme]; ok {
						m["authorizerId"] = a["id"]
						if a["type"] == "COGNITO_USER_POOLS" {
							m["authorizationType"] = "COGNITO_USER_POOLS"
							if s, _ := scopes.([]any); len(s) > 0 {
								m["authorizationScopes"] = s
							}
						} else {
							m["authorizationType"] = "CUSTOM"
						}
						continue
					}
					def, _ := schemes[scheme].(map[string]any)
					switch {
					case strings.EqualFold(str(def, "x-amazon-apigateway-authtype"), "awsSigv4"):
						m["authorizationType"] = "AWS_IAM"
					case str(def, "type") == "apiKey" && strings.EqualFold(str(def, "name"), "x-api-key"):
						m["apiKeyRequired"] = true
					}
				}
			}
			validator := str(op, "x-amazon-apigateway-request-validator")
			if validator == "" {
				validator = str(spec, "x-amazon-apigateway-request-validator")
			}
			if validator != "" {
				id, ok := validatorIDs[validator]
				if !ok {
					return "", nil, badRequest("The request validator %q isn't defined in x-amazon-apigateway-request-validators.", validator)
				}
				m["requestValidatorId"] = id
			}
			responses := doc{}
			for code, raw := range obj(op, "responses") {
				if code == "default" {
					continue
				}
				r, _ := resolveRef(spec, raw).(map[string]any)
				mr := doc{"statusCode": code}
				if headers := obj(r, "headers"); len(headers) > 0 {
					rp := doc{}
					for h := range headers {
						rp["method.response.header."+h] = false
					}
					mr["responseParameters"] = rp
				}
				rm := doc{}
				for mt, c := range obj(r, "content") {
					if ref := schemaName(obj(c.(map[string]any), "schema")); ref != "" {
						rm[mt] = ref
					} else {
						rm[mt] = "Empty"
					}
				}
				if ref := schemaName(obj(r, "schema")); ref != "" {
					rm["application/json"] = ref
				}
				if len(rm) > 0 {
					mr["responseModels"] = rm
				}
				responses[code] = mr
			}
			if len(responses) > 0 {
				m["methodResponses"] = responses
			}
			if ext := obj(op, "x-amazon-apigateway-integration"); ext != nil {
				i, err := importIntegration(ext, str(resource, "id"))
				if err != nil {
					return "", nil, err
				}
				m["methodIntegration"] = i
			}
			methodsOf(resource)[name] = m
		}
	}

	for typ, raw := range obj(spec, "x-amazon-apigateway-gateway-responses") {
		if err := checkResponseType(typ); err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		g, _ := raw.(map[string]any)
		d := doc{"responseType": typ, "defaultResponse": false}
		for _, k := range []string{"statusCode", "responseParameters", "responseTemplates"} {
			if v, ok := g[k]; ok {
				d[k] = v
			}
		}
		if v, ok := d["statusCode"].(float64); ok {
			d["statusCode"] = fmt.Sprint(int(v))
		}
		ensure(api, "_gwresponses")[typ] = d
	}
	return title, warnings, nil
}

func mustID(newID func() (string, error)) string {
	id, err := newID()
	if err != nil {
		panic(err)
	}
	return id
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

// resolveRef follows a local $ref ("#/components/parameters/x") once.
func resolveRef(spec doc, v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	ref, ok := m["$ref"].(string)
	if !ok || !strings.HasPrefix(ref, "#/") {
		return v
	}
	var cur any = spec
	for _, part := range strings.Split(ref[2:], "/") {
		next, _ := cur.(map[string]any)
		if cur = next[part]; cur == nil {
			return v
		}
	}
	return cur
}

// schemaName is the model a schema refers to: the last part of its $ref.
func schemaName(schema doc) string {
	ref := str(schema, "$ref")
	if ref == "" {
		return ""
	}
	return ref[strings.LastIndex(ref, "/")+1:]
}

func importIntegration(ext doc, resourceID string) (doc, error) {
	i := doc{"type": strings.ToUpper(str(ext, "type")), "passthroughBehavior": "WHEN_NO_MATCH", "timeoutInMillis": float64(29000),
		"cacheNamespace": resourceID, "cacheKeyParameters": []any{}}
	if !integrationTypes[str(i, "type")] {
		return nil, badRequest("Invalid integration type %q in x-amazon-apigateway-integration.", str(ext, "type"))
	}
	if str(i, "type") != "MOCK" {
		i["connectionType"] = "INTERNET"
	}
	if v := str(ext, "httpMethod"); v != "" {
		i["httpMethod"] = v
	}
	if v := str(ext, "passthroughBehavior"); v != "" {
		i["passthroughBehavior"] = strings.ToUpper(v)
	}
	for _, k := range []string{"uri", "credentials", "requestParameters", "requestTemplates", "contentHandling", "timeoutInMillis",
		"cacheNamespace", "cacheKeyParameters", "connectionType", "connectionId", "tlsConfig"} {
		if v, ok := ext[k]; ok && v != nil && v != "" {
			i[k] = v
		}
	}
	if responses := obj(ext, "responses"); len(responses) > 0 {
		out := doc{}
		for _, pattern := range sortedKeys(responses) {
			r, _ := responses[pattern].(map[string]any)
			code := fmt.Sprint(r["statusCode"])
			if f, ok := r["statusCode"].(float64); ok {
				code = fmt.Sprint(int(f))
			}
			resp := doc{"statusCode": code}
			if pattern != "default" {
				resp["selectionPattern"] = pattern
			}
			for _, k := range []string{"responseParameters", "responseTemplates", "contentHandling"} {
				if v, ok := r[k]; ok {
					resp[k] = v
				}
			}
			out[code] = resp
		}
		i["integrationResponses"] = out
	}
	return i, nil
}

// ensureResourcePath finds or makes the resources along a path.
func ensureResourcePath(api doc, path string, newID func() (string, error)) (doc, error) {
	cur := obj(resources(api), str(api, "rootResourceId"))
	for _, part := range splitPath(path) {
		var next doc
		for _, r := range resources(api) {
			r := r.(map[string]any)
			if str(r, "parentId") == str(cur, "id") && str(r, "pathPart") == part {
				next = r
			}
		}
		if next == nil {
			if !pathPartPattern.MatchString(part) {
				return nil, badRequest("Invalid path part %q in the path %s.", part, path)
			}
			if err := checkSiblings(api, str(cur, "id"), part, ""); err != nil {
				return nil, err
			}
			id, err := newID()
			if err != nil {
				return nil, err
			}
			p := str(cur, "path")
			if p == "/" {
				p = ""
			}
			next = doc{"id": id, "parentId": str(cur, "id"), "pathPart": part, "path": p + "/" + part}
			resources(api)[id] = next
		}
		cur = next
	}
	return cur, nil
}

// ---- export ----

// exportOpenAPI writes an API (a deployment's snapshot) as OpenAPI 3
// ("oas30") or Swagger 2 ("swagger").
func exportOpenAPI(snap doc, stage, kind, host string, created float64) doc {
	oas3 := kind == "oas30"
	out := doc{}
	info := doc{"title": str(snap, "name"), "version": fromEpoch(created).Format("2006-01-02T15:04:05Z")}
	if d := str(snap, "description"); d != "" {
		info["description"] = d
	}
	out["info"] = info
	if oas3 {
		out["openapi"] = "3.0.1"
		out["servers"] = []any{doc{"url": "https://" + host + "/{basePath}", "variables": doc{"basePath": doc{"default": stage}}}}
	} else {
		out["swagger"] = "2.0"
		out["host"] = host
		out["basePath"] = "/" + stage
		out["schemes"] = []any{"https"}
	}
	validators := doc{}
	for _, v := range obj(snap, "_validators") {
		v := v.(map[string]any)
		validators[str(v, "name")] = doc{"validateRequestBody": boolean(v, "validateRequestBody"), "validateRequestParameters": boolean(v, "validateRequestParameters")}
	}
	if len(validators) > 0 {
		out["x-amazon-apigateway-request-validators"] = validators
	}
	if v := strList(snap, "binaryMediaTypes"); len(v) > 0 {
		out["x-amazon-apigateway-binary-media-types"] = v
	}
	if v := str(snap, "apiKeySource"); v != "" && v != "HEADER" {
		out["x-amazon-apigateway-api-key-source"] = v
	}
	if v := str(snap, "policy"); v != "" {
		var p any
		if json.Unmarshal([]byte(v), &p) == nil {
			out["x-amazon-apigateway-policy"] = p
		}
	}
	gw := doc{}
	for typ, g := range obj(snap, "_gwresponses") {
		g := g.(map[string]any)
		e := doc{}
		for _, k := range []string{"statusCode", "responseParameters", "responseTemplates"} {
			if v, ok := g[k]; ok {
				e[k] = v
			}
		}
		gw[typ] = e
	}
	if len(gw) > 0 {
		out["x-amazon-apigateway-gateway-responses"] = gw
	}

	schemes := doc{}
	authorizerNames := map[string]string{}
	for _, a := range obj(snap, "_authorizers") {
		a := a.(map[string]any)
		name := str(a, "name")
		authorizerNames[str(a, "id")] = name
		scheme := doc{"type": "apiKey", "name": "Authorization", "in": "header"}
		ext := doc{"type": strings.ToLower(str(a, "type"))}
		if str(a, "type") == "COGNITO_USER_POOLS" {
			scheme["x-amazon-apigateway-authtype"] = "cognito_user_pools"
		} else {
			scheme["x-amazon-apigateway-authtype"] = "custom"
		}
		if src := str(a, "identitySource"); strings.HasPrefix(src, "method.request.header.") {
			scheme["name"] = strings.TrimPrefix(src, "method.request.header.")
		} else if src != "" {
			ext["identitySource"] = src
		}
		for _, k := range []string{"authorizerUri", "authorizerCredentials", "identityValidationExpression", "authorizerResultTtlInSeconds", "providerARNs"} {
			if v, ok := a[k]; ok {
				ext[k] = v
			}
		}
		scheme["x-amazon-apigateway-authorizer"] = ext
		schemes[name] = scheme
	}
	usesKey, usesIAM := false, false

	paths := doc{}
	for _, r := range obj(snap, "_resources") {
		r := r.(map[string]any)
		methods := obj(r, "resourceMethods")
		if len(methods) == 0 {
			continue
		}
		item := doc{}
		for name, raw := range methods {
			m := raw.(map[string]any)
			op := doc{}
			if id := str(m, "operationName"); id != "" {
				op["operationId"] = id
			}
			var params []any
			for _, key := range sortedKeys(obj(m, "requestParameters")) {
				parts := strings.SplitN(key, ".", 4)
				if len(parts) < 4 {
					continue
				}
				in := map[string]string{"querystring": "query", "header": "header", "path": "path"}[parts[2]]
				if in == "" {
					continue
				}
				params = append(params, doc{"name": parts[3], "in": in, "required": obj(m, "requestParameters")[key] == true})
			}
			for _, pathPart := range splitPath(str(r, "path")) {
				if strings.HasPrefix(pathPart, "{") && !hasPathParam(params, strings.Trim(pathPart, "{}+")) {
					params = append(params, doc{"name": strings.Trim(pathPart, "{}+"), "in": "path", "required": true})
				}
			}
			if len(params) > 0 {
				op["parameters"] = params
			}
			if models := obj(m, "requestModels"); len(models) > 0 && oas3 {
				content := doc{}
				for mt, model := range models {
					content[mt] = doc{"schema": doc{"$ref": "#/components/schemas/" + fmt.Sprint(model)}}
				}
				op["requestBody"] = doc{"content": content, "required": true}
			} else if len(models) > 0 {
				for _, model := range models {
					op["parameters"] = append(listOf(op["parameters"]), doc{"in": "body", "name": fmt.Sprint(model), "required": true, "schema": doc{"$ref": "#/definitions/" + fmt.Sprint(model)}})
					break
				}
			}
			responses := doc{}
			for code, raw := range obj(m, "methodResponses") {
				mr := raw.(map[string]any)
				resp := doc{"description": code + " response"}
				headers := doc{}
				for h := range obj(mr, "responseParameters") {
					headers[strings.TrimPrefix(h, "method.response.header.")] = doc{"schema": doc{"type": "string"}}
					if !oas3 {
						headers[strings.TrimPrefix(h, "method.response.header.")] = doc{"type": "string"}
					}
				}
				if len(headers) > 0 {
					resp["headers"] = headers
				}
				if models := obj(mr, "responseModels"); len(models) > 0 {
					content := doc{}
					for mt, model := range models {
						ref := "#/components/schemas/" + fmt.Sprint(model)
						if !oas3 {
							ref = "#/definitions/" + fmt.Sprint(model)
						}
						content[mt] = doc{"schema": doc{"$ref": ref}}
					}
					if oas3 {
						resp["content"] = content
					} else if s, ok := content["application/json"]; ok {
						resp["schema"] = s.(doc)["schema"]
					}
				}
				responses[code] = resp
			}
			if len(responses) > 0 {
				op["responses"] = responses
			}
			var security []any
			switch str(m, "authorizationType") {
			case "CUSTOM", "COGNITO_USER_POOLS":
				scopes := []any{}
				if s, ok := m["authorizationScopes"].([]any); ok {
					scopes = s
				}
				security = append(security, doc{authorizerNames[str(m, "authorizerId")]: scopes})
			case "AWS_IAM":
				usesIAM = true
				security = append(security, doc{"sigv4": []any{}})
			}
			if boolean(m, "apiKeyRequired") {
				usesKey = true
				security = append(security, doc{"api_key": []any{}})
			}
			if len(security) > 0 {
				op["security"] = security
			}
			if id := str(m, "requestValidatorId"); id != "" {
				if v := obj(obj(snap, "_validators"), id); v != nil {
					op["x-amazon-apigateway-request-validator"] = str(v, "name")
				}
			}
			if i := obj(m, "methodIntegration"); i != nil {
				op["x-amazon-apigateway-integration"] = exportIntegration(i)
			}
			key := strings.ToLower(name)
			if name == "ANY" {
				key = "x-amazon-apigateway-any-method"
			}
			item[key] = op
		}
		paths[str(r, "path")] = item
	}
	out["paths"] = paths
	if usesKey {
		schemes["api_key"] = doc{"type": "apiKey", "name": "x-api-key", "in": "header"}
	}
	if usesIAM {
		schemes["sigv4"] = doc{"type": "apiKey", "name": "Authorization", "in": "header", "x-amazon-apigateway-authtype": "awsSigv4"}
	}
	models := doc{}
	for name, m := range obj(snap, "_models") {
		var schema any
		if json.Unmarshal([]byte(str(m.(map[string]any), "schema")), &schema) == nil && schema != nil {
			models[name] = schema
		}
	}
	if oas3 {
		components := doc{}
		if len(models) > 0 {
			components["schemas"] = models
		}
		if len(schemes) > 0 {
			components["securitySchemes"] = schemes
		}
		if len(components) > 0 {
			out["components"] = components
		}
	} else {
		if len(models) > 0 {
			out["definitions"] = models
		}
		if len(schemes) > 0 {
			out["securityDefinitions"] = schemes
		}
	}
	return out
}

func hasPathParam(params []any, name string) bool {
	for _, p := range params {
		if p.(map[string]any)["name"] == name && p.(map[string]any)["in"] == "path" {
			return true
		}
	}
	return false
}

func exportIntegration(i doc) doc {
	out := doc{"type": strings.ToLower(str(i, "type")), "passthroughBehavior": strings.ToLower(str(i, "passthroughBehavior"))}
	if v := str(i, "httpMethod"); v != "" {
		out["httpMethod"] = v
	}
	for _, k := range []string{"uri", "credentials", "requestParameters", "requestTemplates", "contentHandling", "connectionType", "connectionId"} {
		if v, ok := i[k]; ok {
			out[k] = v
		}
	}
	if v := num(i, "timeoutInMillis"); v != 0 && v != 29000 {
		out["timeoutInMillis"] = v
	}
	if responses := obj(i, "integrationResponses"); len(responses) > 0 {
		r := doc{}
		for _, code := range sortedKeys(responses) {
			resp := responses[code].(map[string]any)
			key := str(resp, "selectionPattern")
			if key == "" {
				key = "default"
			}
			e := doc{"statusCode": code}
			for _, k := range []string{"responseParameters", "responseTemplates", "contentHandling"} {
				if v, ok := resp[k]; ok {
					e[k] = v
				}
			}
			r[key] = e
		}
		out["responses"] = r
	}
	return out
}

func asDoc(v any) doc { d, _ := v.(map[string]any); return d }

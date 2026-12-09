package apigateway

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// child is a kind of thing that lives inside a REST API's document and has
// the usual create, get, list, update and delete operations.
type child struct {
	name    string // Authorizer: CreateAuthorizer, GetAuthorizer, GetAuthorizers
	field   string // "_authorizers"
	label   string // the input member that names one: "authorizerId"
	byName  bool   // keyed by its name member, not a generated id
	idField string // the member that holds the key in the output: "id"
	missing string
	exists  string
	build   func(s *Service, api, in doc) (doc, error)
	patch   patchSpec
	check   func(api, d doc) error
}

func init() {
	for _, ch := range children {
		ch := ch
		ops["Create"+ch.name] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
			api, err := s.loadAPI(c, st, str(in, "restApiId"))
			if err != nil {
				return nil, err
			}
			d, err := ch.build(s, api, in)
			if err != nil {
				return nil, err
			}
			all := ensure(api, ch.field)
			var key string
			if ch.byName {
				key = str(d, "name")
				if all[key] != nil {
					return nil, conflict("%s", ch.exists)
				}
			} else if ch.idField == "version" {
				key = str(d, "version")
				if all[key] != nil {
					return nil, conflict("%s", ch.exists)
				}
			} else if key, err = s.newID(); err != nil {
				return nil, err
			}
			if ch.idField == "id" {
				d["id"] = key
				if ch.byName {
					if d["id"], err = s.newID(); err != nil {
						return nil, err
					}
				}
			}
			all[key] = d
			if err := s.saveAPI(st, api); err != nil {
				return nil, err
			}
			return clone(d), nil
		}
		ops["Get"+ch.name] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
			api, err := s.loadAPI(c, st, str(in, "restApiId"))
			if err != nil {
				return nil, err
			}
			d := obj(ensure(api, ch.field), str(in, ch.label))
			if d == nil {
				return nil, notFound("%s", ch.missing)
			}
			return clone(d), nil
		}
		ops["Get"+ch.name+"s"] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
			api, err := s.loadAPI(c, st, str(in, "restApiId"))
			if err != nil {
				return nil, err
			}
			all := ensure(api, ch.field)
			keys := sortedKeys(all)
			items := make([]doc, 0, len(keys))
			for _, k := range keys {
				items = append(items, clone(all[k].(map[string]any)))
			}
			return listOutput(in, items)
		}
		ops["Update"+ch.name] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
			api, err := s.loadAPI(c, st, str(in, "restApiId"))
			if err != nil {
				return nil, err
			}
			d := obj(ensure(api, ch.field), str(in, ch.label))
			if d == nil {
				return nil, notFound("%s", ch.missing)
			}
			ops, err := patchOps(in)
			if err != nil {
				return nil, err
			}
			if err := applyPatch(d, ops, ch.patch); err != nil {
				return nil, err
			}
			if ch.check != nil {
				if err := ch.check(api, d); err != nil {
					return nil, err
				}
			}
			s.auth.forgetAPI(str(api, "id"))
			return clone(d), s.saveAPI(st, api)
		}
		ops["Delete"+ch.name] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
			api, err := s.loadAPI(c, st, str(in, "restApiId"))
			if err != nil {
				return nil, err
			}
			all := ensure(api, ch.field)
			if all[str(in, ch.label)] == nil {
				return nil, notFound("%s", ch.missing)
			}
			delete(all, str(in, ch.label))
			s.auth.forgetAPI(str(api, "id"))
			return nil, s.saveAPI(st, api)
		}
	}
	associateDocumentationVersion()
}

var children = []child{
	{name: "Authorizer", field: "_authorizers", label: "authorizerId", idField: "id", missing: "Invalid Authorizer identifier specified",
		build: buildAuthorizer, check: checkAuthorizer,
		patch: patchSpec{Fields: map[string]bool{"name": true, "type": true, "authType": true, "authorizerUri": true, "authorizerCredentials": true,
			"identitySource": true, "identityValidationExpression": true, "authorizerResultTtlInSeconds": true, "providerARNs": true},
			Types: map[string]string{"authorizerResultTtlInSeconds": "int"}}},
	{name: "Model", field: "_models", label: "modelName", byName: true, idField: "id", missing: "Invalid model name specified",
		exists: "Model name already exists for this REST API", build: buildModel,
		patch: patchSpec{Fields: map[string]bool{"name": true, "description": true, "schema": true}}},
	{name: "RequestValidator", field: "_validators", label: "requestValidatorId", idField: "id", missing: "Invalid Request Validator identifier specified",
		build: buildValidator,
		patch: patchSpec{Fields: map[string]bool{"name": true, "validateRequestBody": true, "validateRequestParameters": true},
			Types: map[string]string{"validateRequestBody": "bool", "validateRequestParameters": "bool"}}},
	{name: "DocumentationPart", field: "_docparts", label: "documentationPartId", idField: "id", missing: "Invalid Documentation part identifier specified",
		build: buildDocPart, patch: patchSpec{Fields: map[string]bool{"properties": true, "location": true}}},
	{name: "DocumentationVersion", field: "_docversions", label: "documentationVersion", idField: "version", missing: "Invalid Documentation version specified",
		exists: "Documentation version already exists for this REST API", build: buildDocVersion,
		patch: patchSpec{Fields: map[string]bool{"description": true}}},
}

var authorizerTypes = map[string]bool{"TOKEN": true, "REQUEST": true, "COGNITO_USER_POOLS": true}

func buildAuthorizer(s *Service, api, in doc) (doc, error) {
	d := doc{}
	for _, k := range []string{"name", "type", "authType", "authorizerUri", "authorizerCredentials", "identitySource",
		"identityValidationExpression", "authorizerResultTtlInSeconds", "providerARNs"} {
		if v, ok := in[k]; ok && v != nil && v != "" {
			d[k] = v
		}
	}
	if str(d, "name") == "" {
		return nil, badRequest("Authorizer name is required.")
	}
	if str(d, "type") == "" {
		return nil, badRequest("Authorizer type is required. Valid types are TOKEN, REQUEST and COGNITO_USER_POOLS.")
	}
	if str(d, "identitySource") == "" && str(d, "type") != "REQUEST" {
		d["identitySource"] = "method.request.header.Authorization"
	}
	if _, ok := d["authorizerResultTtlInSeconds"]; !ok && str(d, "type") != "COGNITO_USER_POOLS" {
		d["authorizerResultTtlInSeconds"] = float64(300)
	}
	return d, checkAuthorizer(api, d)
}

func checkAuthorizer(api, d doc) error {
	typ := str(d, "type")
	if !authorizerTypes[typ] {
		return badRequest("Invalid authorizer type specified: %s. Valid types are TOKEN, REQUEST and COGNITO_USER_POOLS.", typ)
	}
	switch typ {
	case "COGNITO_USER_POOLS":
		if len(strList(d, "providerARNs")) == 0 {
			return badRequest("A COGNITO_USER_POOLS authorizer needs providerARNs.")
		}
	default:
		if str(d, "authorizerUri") == "" {
			return badRequest("A %s authorizer needs an authorizerUri.", typ)
		}
		if typ == "REQUEST" && str(d, "identitySource") == "" && num(d, "authorizerResultTtlInSeconds") > 0 {
			return badRequest("A REQUEST authorizer with a result TTL above 0 needs an identitySource.")
		}
	}
	if ttl := num(d, "authorizerResultTtlInSeconds"); ttl < 0 || ttl > 3600 {
		return badRequest("authorizerResultTtlInSeconds must be between 0 and 3600.")
	}
	if re := str(d, "identityValidationExpression"); re != "" {
		if _, err := regexp.Compile(re); err != nil {
			return badRequest("Invalid identityValidationExpression: %v", err)
		}
	}
	return nil
}

func buildModel(s *Service, api, in doc) (doc, error) {
	name := str(in, "name")
	if name == "" {
		return nil, badRequest("Model name is required.")
	}
	d := doc{"name": name, "contentType": str(in, "contentType")}
	if str(d, "contentType") == "" {
		d["contentType"] = "application/json"
	}
	if v := str(in, "description"); v != "" {
		d["description"] = v
	}
	if v := str(in, "schema"); v != "" {
		var parsed any
		if err := json.Unmarshal([]byte(v), &parsed); err != nil {
			return nil, badRequest("Invalid model schema specified. Schema must be valid JSON: %v", err)
		}
		d["schema"] = v
	}
	return d, nil
}

func buildValidator(s *Service, api, in doc) (doc, error) {
	return doc{"name": str(in, "name"), "validateRequestBody": boolean(in, "validateRequestBody"),
		"validateRequestParameters": boolean(in, "validateRequestParameters")}, nil
}

func buildDocPart(s *Service, api, in doc) (doc, error) {
	loc := obj(in, "location")
	if loc == nil || str(loc, "type") == "" {
		return nil, badRequest("A documentation part needs a location with a type.")
	}
	if str(in, "properties") == "" {
		return nil, badRequest("A documentation part needs properties.")
	}
	return doc{"location": loc, "properties": str(in, "properties")}, nil
}

func buildDocVersion(s *Service, api, in doc) (doc, error) {
	v := str(in, "documentationVersion")
	if v == "" {
		return nil, badRequest("A documentation version needs a documentationVersion.")
	}
	d := doc{"version": v, "createdDate": epoch(s.now())}
	if x := str(in, "description"); x != "" {
		d["description"] = x
	}
	// A version keeps the documentation parts as they are now.
	parts := obj(api, "_docparts")
	var snapshot []any
	for _, id := range sortedKeys(parts) {
		snapshot = append(snapshot, clone(obj(parts, id)))
	}
	ensure(api, "_docsnapshots")[v] = snapshot
	return d, nil
}

// ---- gateway responses ----

// gatewayResponseDefaults are the response types and their status codes. The
// default body is {"message": "..."} with the message the gateway chose.
var gatewayResponseDefaults = map[string]int{
	"ACCESS_DENIED": 403, "API_CONFIGURATION_ERROR": 500, "AUTHORIZER_CONFIGURATION_ERROR": 500, "AUTHORIZER_FAILURE": 500,
	"BAD_REQUEST_BODY": 400, "BAD_REQUEST_PARAMETERS": 400, "DEFAULT_4XX": 0, "DEFAULT_5XX": 0, "EXPIRED_TOKEN": 403,
	"INTEGRATION_FAILURE": 504, "INTEGRATION_TIMEOUT": 504, "INVALID_API_KEY": 403, "INVALID_SIGNATURE": 403,
	"MISSING_AUTHENTICATION_TOKEN": 403, "QUOTA_EXCEEDED": 429, "REQUEST_TOO_LARGE": 413, "RESOURCE_NOT_FOUND": 404,
	"THROTTLED": 429, "UNAUTHORIZED": 401, "UNSUPPORTED_MEDIA_TYPE": 415, "WAF_FILTERED": 403,
}

func defaultGatewayResponse(typ string) doc {
	d := doc{"responseType": typ, "defaultResponse": true, "responseParameters": doc{}, "responseTemplates": doc{"application/json": "{\"message\":$context.error.messageString}"}}
	if code := gatewayResponseDefaults[typ]; code != 0 {
		d["statusCode"] = itoa(code)
	}
	return d
}

func itoa(n int) string { return strconv.Itoa(n) }

func checkResponseType(typ string) error {
	if _, ok := gatewayResponseDefaults[typ]; !ok {
		return badRequest("Invalid response type %q specified. Valid types are %s.", typ, strings.Join(responseTypes(), ", "))
	}
	return nil
}

func responseTypes() []string {
	var out []string
	for k := range gatewayResponseDefaults {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func init() {
	ops["PutGatewayResponse"] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
		api, err := s.loadAPI(c, st, str(in, "restApiId"))
		if err != nil {
			return nil, err
		}
		typ := str(in, "responseType")
		if err := checkResponseType(typ); err != nil {
			return nil, err
		}
		d := doc{"responseType": typ, "defaultResponse": false}
		for _, k := range []string{"statusCode", "responseParameters", "responseTemplates"} {
			if v, ok := in[k]; ok && v != nil {
				d[k] = v
			}
		}
		ensure(api, "_gwresponses")[typ] = d
		return clone(d), s.saveAPI(st, api)
	}
	ops["GetGatewayResponse"] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
		api, err := s.loadAPI(c, st, str(in, "restApiId"))
		if err != nil {
			return nil, err
		}
		typ := str(in, "responseType")
		if err := checkResponseType(typ); err != nil {
			return nil, err
		}
		if d := obj(ensure(api, "_gwresponses"), typ); d != nil {
			return clone(d), nil
		}
		return defaultGatewayResponse(typ), nil
	}
	ops["GetGatewayResponses"] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
		api, err := s.loadAPI(c, st, str(in, "restApiId"))
		if err != nil {
			return nil, err
		}
		var items []doc
		for _, typ := range responseTypes() {
			if d := obj(ensure(api, "_gwresponses"), typ); d != nil {
				items = append(items, clone(d))
			} else {
				items = append(items, defaultGatewayResponse(typ))
			}
		}
		return listOutput(in, items)
	}
	ops["UpdateGatewayResponse"] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
		api, err := s.loadAPI(c, st, str(in, "restApiId"))
		if err != nil {
			return nil, err
		}
		typ := str(in, "responseType")
		if err := checkResponseType(typ); err != nil {
			return nil, err
		}
		d := obj(ensure(api, "_gwresponses"), typ)
		if d == nil {
			d = doc{"responseType": typ, "defaultResponse": false}
			ensure(api, "_gwresponses")[typ] = d
		}
		ops, err := patchOps(in)
		if err != nil {
			return nil, err
		}
		if err := applyPatch(d, ops, patchSpec{Fields: map[string]bool{"statusCode": true, "responseParameters": true, "responseTemplates": true}}); err != nil {
			return nil, err
		}
		return clone(d), s.saveAPI(st, api)
	}
	ops["DeleteGatewayResponse"] = func(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
		api, err := s.loadAPI(c, st, str(in, "restApiId"))
		if err != nil {
			return nil, err
		}
		typ := str(in, "responseType")
		if err := checkResponseType(typ); err != nil {
			return nil, err
		}
		delete(ensure(api, "_gwresponses"), typ)
		return nil, s.saveAPI(st, api)
	}
}

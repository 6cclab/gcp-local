package apigateway

import (
	"encoding/json"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
	"gopkg.in/yaml.v3"
)

const integrationExtension = "x-amazon-apigateway-integration"
const authorizerExtension = "x-amazon-apigateway-authorizer"
const corsExtension = "x-amazon-apigateway-cors"

func (s *Service) httpImport(api, in doc) error {
	spec, err := gateway.DecodeOpenAPI([]byte(str(in, "body")))
	if err != nil {
		return badRequest("%v", err)
	}
	info := obj(spec, "info")
	if !strings.HasPrefix(str(spec, "openapi"), "3.") || str(info, "title") == "" {
		return badRequest("A valid OpenAPI 3 document with an API title is required")
	}
	api["name"] = str(info, "title")
	for _, field := range []string{"description", "version"} {
		delete(api, field)
		if value := str(info, field); value != "" {
			api[field] = value
		}
	}
	for _, field := range []string{"_routes", "_integrations", "_authorizers", "corsConfiguration", "warnings", "importInfo"} {
		delete(api, field)
	}
	if cors := obj(spec, corsExtension); cors != nil {
		api["corsConfiguration"] = cors
	}
	if endpoint := obj(spec, "x-amazon-apigateway-endpoint-configuration"); endpoint != nil {
		maps.Copy(api, httpFields(endpoint, "disableExecuteApiEndpoint"))
	}
	authorizers := map[string]doc{}
	for _, name := range sortedKeys(obj(obj(spec, "components"), "securitySchemes")) {
		security := obj(obj(obj(spec, "components"), "securitySchemes"), name)
		ext := obj(security, authorizerExtension)
		if ext == nil {
			continue
		}
		id, err := s.newID()
		if err != nil {
			return err
		}
		auth := clone(ext)
		auth["authorizerId"], auth["name"], auth["authorizerType"] = id, name, strings.ToUpper(str(ext, "type"))
		delete(auth, "type")
		if source := str(ext, "identitySource"); source != "" {
			auth["identitySource"] = strings.Split(source, ",")
		}
		if err := validateHTTPAuthorizer(auth); err != nil {
			return err
		}
		authorizers[name] = auth
		ensure(api, "_authorizers")[id] = auth
	}
	var warnings []string
	integrationRefs := map[string]string{}
	paths := obj(spec, "paths")
	for _, path := range sortedKeys(paths) {
		pathItem := obj(paths, path)
		for _, verb := range sortedKeys(pathItem) {
			method := openAPIMethods[verb]
			if method == "" {
				continue
			}
			operation := obj(pathItem, verb)
			key := method + " " + path
			if boolean(operation, "isDefaultRoute") && method == "ANY" {
				key = "$default"
			}
			if !validHTTPRouteKey(key) {
				return badRequest("Invalid route key: %s", key)
			}
			ext := obj(operation, integrationExtension)
			if ext == nil {
				warnings = append(warnings, "No integration defined for "+key)
				continue
			}
			ref := str(ext, "$ref")
			integrationID := integrationRefs[ref]
			if integrationID == "" {
				if ref != "" {
					target, ok := lookupRef(ref, spec, nil)
					if !ok {
						return badRequest("Invalid integration reference %s", ref)
					}
					ext, _ = target.(doc)
				}
				integrationID, err = s.newID()
				if err != nil {
					return err
				}
				integration := httpFields(ext, "integrationSubtype payloadFormatVersion requestParameters responseParameters connectionType connectionId timeoutInMillis tlsConfig")
				integration["integrationId"] = integrationID
				integration["integrationType"] = strings.ToUpper(str(ext, "type"))
				for source, destination := range map[string]string{"uri": "integrationUri", "httpMethod": "integrationMethod", "credentials": "credentialsArn"} {
					if value := str(ext, source); value != "" {
						integration[destination] = value
					}
				}
				httpChildDefaults(integration, httpResources["integrations"], "")
				if err := validateHTTPIntegration(integration); err != nil {
					return err
				}
				ensure(api, "_integrations")[integrationID] = integration
				if ref != "" {
					integrationRefs[ref] = integrationID
				}
			}
			id, err := s.newID()
			if err != nil {
				return err
			}
			route := doc{"routeId": id, "routeKey": key, "target": "integrations/" + integrationID}
			httpChildDefaults(route, httpResources["routes"], "")
			security, ok := operation["security"]
			if !ok {
				security = spec["security"]
			}
			for _, requirement := range listOf(security) {
				requirement, _ := requirement.(doc)
				for _, name := range sortedKeys(requirement) {
					if auth := authorizers[name]; auth != nil {
						route["authorizerId"] = auth["authorizerId"]
						route["authorizationScopes"] = requirement[name]
						route["authorizationType"] = "CUSTOM"
						if str(auth, "authorizerType") == "JWT" {
							route["authorizationType"] = "JWT"
						}
					}
				}
			}
			ensure(api, "_routes")[id] = route
		}
	}
	if len(warnings) > 0 {
		if boolean(in, "failOnWarnings") {
			return badRequest("%s", strings.Join(warnings, "; "))
		}
		api["warnings"] = warnings
	}
	return nil
}

func httpExport(api, in doc) (doc, error) {
	if str(in, "specification") != "OAS30" {
		return nil, badRequest("Invalid specification. Valid value is OAS30")
	}
	source := api
	if stageName := str(in, "stageName"); stageName != "" {
		stage := obj(obj(api, "_stages"), stageName)
		if stage == nil {
			return nil, notFound("Invalid stage identifier specified")
		}
		source = obj(obj(obj(api, "_deployments"), str(stage, "deploymentId")), "_snapshot")
	}
	info := doc{"title": str(api, "name"), "version": "1.0"}
	maps.Copy(info, httpFields(api, "version description"))
	spec := doc{"openapi": "3.0.1", "info": info, "paths": doc{}}
	extensions := in["includeExtensions"] != false
	if extensions {
		if cors := obj(source, "corsConfiguration"); cors != nil {
			spec[corsExtension] = cors
		}
		if boolean(source, "disableExecuteApiEndpoint") {
			spec["x-amazon-apigateway-endpoint-configuration"] = doc{"disableExecuteApiEndpoint": true}
		}
	}
	authorizers := obj(source, "_authorizers")
	if extensions && len(authorizers) > 0 {
		schemes := ensure(ensure(spec, "components"), "securitySchemes")
		for _, auth := range httpRows(authorizers) {
			ext := httpFields(auth, "jwtConfiguration authorizerUri authorizerCredentialsArn authorizerPayloadFormatVersion authorizerResultTtlInSeconds enableSimpleResponses")
			ext["type"] = strings.ToLower(str(auth, "authorizerType"))
			ext["identitySource"] = strings.Join(strList(auth, "identitySource"), ",")
			schemes[str(auth, "name")] = doc{"type": "apiKey", "name": "Authorization", "in": "header", authorizerExtension: ext}
		}
	}
	for _, route := range httpRows(obj(source, "_routes")) {
		key := str(route, "routeKey")
		method, path, _ := strings.Cut(key, " ")
		operation := doc{"responses": doc{"default": doc{"description": "Default response"}}}
		if key == "$default" {
			method, path = "ANY", "/$default"
			operation["isDefaultRoute"] = true
		}
		verb := strings.ToLower(method)
		if verb == "any" {
			verb = "x-amazon-apigateway-any-method"
		}
		if auth := obj(authorizers, str(route, "authorizerId")); extensions && auth != nil {
			scopes := strList(route, "authorizationScopes")
			if scopes == nil {
				scopes = []string{}
			}
			operation["security"] = []doc{{str(auth, "name"): scopes}}
		}
		if integration := obj(obj(source, "_integrations"), strings.TrimPrefix(str(route, "target"), "integrations/")); extensions && integration != nil {
			ext := httpFields(integration, "integrationSubtype payloadFormatVersion requestParameters responseParameters connectionType connectionId timeoutInMillis tlsConfig")
			ext["type"] = strings.ToLower(str(integration, "integrationType"))
			for source, destination := range map[string]string{"integrationUri": "uri", "integrationMethod": "httpMethod", "credentialsArn": "credentials"} {
				if value := str(integration, source); value != "" {
					ext[destination] = value
				}
			}
			operation[integrationExtension] = ext
		}
		ensure(obj(spec, "paths"), path)[verb] = operation
	}
	var (
		body []byte
		err  error
	)
	outputType := str(in, "outputType")
	switch outputType {
	case "JSON":
		body, err = json.Marshal(spec)
	case "YAML":
		body, err = yaml.Marshal(spec)
	default:
		return nil, badRequest("Invalid output type. Valid values are JSON and YAML")
	}
	return doc{"body": string(body), "contentType": "application/" + strings.ToLower(outputType)}, err
}

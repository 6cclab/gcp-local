package template

import (
	"regexp"
	"strings"
)

type apiModel struct {
	id       string
	props    Object
	attrs    Object
	implicit bool
	// paths collects the operations events add to a body SAM manages.
	paths Object
	// events are the Api events that add routes to the API.
	events []apiEventInfo
}

func (m *apiModel) managed() bool {
	return m.props["DefinitionBody"] == nil && m.props["DefinitionUri"] == nil
}

var restAPIProperties = strings.Fields(`AccessLogSetting AlwaysDeploy ApiKeySourceType BinaryMediaTypes CacheClusterEnabled CacheClusterSize
	CanarySetting DefinitionBody DefinitionUri Description DisableExecuteApiEndpoint EndpointConfiguration FailOnWarnings
	MethodSettings MinimumCompressionSize Name OpenApiVersion StageName Tags TracingEnabled Variables Auth Cors Domain Models`)

var httpAPIProperties = strings.Fields(`AccessLogSettings CorsConfiguration DefaultRouteSettings DefinitionBody DefinitionUri
	Description DisableExecuteApiEndpoint Domain FailOnWarnings RouteSettings StageName StageVariables Tags`)

func (s *sam) registerAPI(id string, r Object, http bool) {
	section, models := "Api", s.rest
	if http {
		section, models = "HttpApi", s.http
	}
	models[id] = &apiModel{id: id, props: s.withGlobals(section, obj(r["Properties"])), attrs: attributes(r, mainAttributes...), paths: Object{}}
	if models[id].props == nil {
		models[id].props = Object{}
	}
}

// apiFor finds the API an event adds a route to, creating the implicit one
// (ServerlessRestApi, ServerlessHttpApi) the first time it is needed.
func (s *sam) apiFor(fn, event string, p Object, http bool) (*apiModel, error) {
	models, property, implicit, section := s.rest, "RestApiId", "ServerlessRestApi", "Api"
	if http {
		models, property, implicit, section = s.http, "ApiId", "ServerlessHttpApi", "HttpApi"
	}
	given := p[property]
	if given == nil {
		if models[implicit] == nil {
			props := Object{}
			if !http {
				props["StageName"] = "Prod"
			}
			if global := s.globals[section]; global != nil {
				props = mergeGlobals(global, props).(Object)
				if !http {
					props["StageName"] = "Prod"
				}
			}
			models[implicit] = &apiModel{id: implicit, props: props, implicit: true, paths: Object{}, attrs: Object{}}
		}
		return models[implicit], nil
	}
	id, _ := given.(string)
	if o := obj(given); o != nil {
		id, _ = o["Ref"].(string)
	}
	if model := models[id]; model != nil {
		return model, nil
	}
	return nil, eventError(fn, event, "%s must reference an AWS::Serverless::%s resource in the same template.", property, section)
}

var apiPathParameter = regexp.MustCompile(`^(.+)/$`)

func (s *sam) apiEvent(f *fnContext, name string, p Object, http bool) error {
	path, method := String(p["Path"]), String(p["Method"])
	if http && p["Path"] == nil && p["Method"] == nil {
		path, method = "$default", "x-amazon-apigateway-any-method"
	} else if p["Path"] == nil || p["Method"] == nil {
		return eventError(f.id, name, "Missing required property 'Path' or 'Method'.")
	}
	unsupported := []string{"RequestParameters", "RequestValidatorId"}
	if http {
		unsupported = append(unsupported, "Auth", "RequestModel")
	}
	for _, property := range unsupported {
		if p[property] != nil {
			return eventError(f.id, name, "aws-local doesn't support %s on API events.", property)
		}
	}
	eventAuth := obj(p["Auth"])
	if err := checkProperties(f.id, "the Auth of an Api event", eventAuth, eventAuthProperties...); err != nil {
		return err
	}
	if eventAuth["ResourcePolicy"] != nil {
		return eventError(f.id, name, "aws-local doesn't support ResourcePolicy on API events. Set it in the Auth of the API.")
	}
	model, err := s.apiFor(f.id, name, p, http)
	if err != nil {
		return err
	}
	method = strings.ToLower(method)
	any := method == "any" || method == "x-amazon-apigateway-any-method"
	if any {
		method = "x-amazon-apigateway-any-method"
	}
	if path != "$default" && !strings.HasPrefix(path, "/") {
		return eventError(f.id, name, "Path must start with '/'.")
	}
	if !model.managed() && (eventAuth != nil || p["RequestModel"] != nil) {
		return eventError(f.id, name, "aws-local applies Auth and RequestModel only to an API whose definition SAM builds from its events. Remove DefinitionBody and DefinitionUri from the API.")
	}
	if model.managed() {
		model.events = append(model.events, apiEventInfo{fn: f, path: path, method: method, auth: eventAuth, requestModel: obj(p["RequestModel"])})
		operations := obj(model.paths[path])
		if operations == nil {
			operations = Object{}
			model.paths[path] = operations
		}
		if operations[method] != nil {
			return eventError(f.id, name, "API method '%s' defined multiple times for path '%s'.", method, path)
		}
		integration := Object{
			"httpMethod": "POST", "type": "aws_proxy",
			"uri": subWith("arn:${AWS::Partition}:apigateway:${AWS::Region}:lambda:path/2015-03-31/functions/${__FunctionArn__}/invocations", Object{"__FunctionArn__": f.arn}),
		}
		if http {
			integration["payloadFormatVersion"] = "2.0"
			if v := p["PayloadFormatVersion"]; v != nil {
				integration["payloadFormatVersion"] = v
			}
			if v := p["TimeoutInMillis"]; v != nil {
				integration["timeoutInMillis"] = v
			}
		}
		operations[method] = Object{"x-amazon-apigateway-integration": integration, "responses": Object{}}
	}
	// The permission names the stage; AWS allows every stage of the API.
	suffix, stage := "", "*"
	resource := apiPathParameter.ReplaceAllString(path, "$1")
	verb := "*"
	if !any {
		verb = strings.ToUpper(method)
	}
	arn := "${__ApiId__}/${__Stage__}/" + verb + resource
	if path == "$default" {
		arn = "${__ApiId__}/${__Stage__}/" + "$default"
	}
	if !http {
		suffix = "Prod"
		if !model.implicit {
			suffix = "Stage"
			if stageName, ok := model.props["StageName"].(string); ok && stageName != "" {
				suffix = stageName
			}
		}
		if !alphanumeric.MatchString(suffix) {
			suffix = digest10(suffix)
		}
	}
	return s.permission(f, f.id+name+"Permission"+suffix, "apigateway.amazonaws.com", Object{
		"SourceArn": subWith("arn:${AWS::Partition}:execute-api:${AWS::Region}:${AWS::AccountId}:"+arn, Object{"__ApiId__": ref(model.id), "__Stage__": stage}),
	})
}

func stageLogicalID(api string, stageName any) string {
	name, isString := stageName.(string)
	switch {
	case isString && alphanumeric.MatchString(name):
		return api + name + "Stage"
	case isString && name != "":
		return api + "Stage" + digest10(name)
	}
	return api + "Stage"
}

func definitionLocation(id string, props Object) (Object, error) {
	if props["DefinitionUri"] == nil {
		return nil, nil
	}
	return s3Location(id, "DefinitionUri", props["DefinitionUri"], "Bucket", "Key", "Version")
}

func (s *sam) emitREST(m *apiModel) error {
	if err := checkProperties(m.id, "AWS::Serverless::Api", m.props, restAPIProperties...); err != nil {
		return err
	}
	stageName := m.props["StageName"]
	if stageName == nil {
		return samError(m.id, "Missing required property 'StageName'.")
	}
	if m.props["DefinitionBody"] != nil && m.props["DefinitionUri"] != nil {
		return samError(m.id, "Specify either 'DefinitionUri' or 'DefinitionBody' property and not both.")
	}
	api := Object{}
	for _, key := range []string{"Name", "Description", "BinaryMediaTypes", "MinimumCompressionSize", "DisableExecuteApiEndpoint", "FailOnWarnings", "ApiKeySourceType"} {
		if v := m.props[key]; v != nil {
			api[key] = v
		}
	}
	switch endpoint := m.props["EndpointConfiguration"].(type) {
	case string:
		api["EndpointConfiguration"] = Object{"Types": []any{endpoint}}
		api["Parameters"] = Object{"endpointConfigurationTypes": endpoint}
	case map[string]any:
		configuration := Object{"Types": []any{endpoint["Type"]}}
		api["Parameters"] = Object{"endpointConfigurationTypes": endpoint["Type"]}
		if v := endpoint["VPCEndpointIds"]; v != nil {
			configuration["VpcEndpointIds"] = v
		}
		api["EndpointConfiguration"] = configuration
	}
	var body any
	var hashed any
	switch {
	case m.props["DefinitionBody"] != nil:
		if err := s.editRESTDefinition(m, nil); err != nil {
			return err
		}
		body = m.props["DefinitionBody"]
		api["Body"], hashed = body, body
	case m.props["DefinitionUri"] != nil:
		if err := s.editRESTDefinition(m, nil); err != nil {
			return err
		}
		location, err := definitionLocation(m.id, m.props)
		if err != nil {
			return err
		}
		api["BodyS3Location"], hashed = location, location
	default:
		document := Object{"info": Object{"version": "1.0", "title": ref("AWS::StackName")}, "paths": m.paths}
		if version, ok := m.props["OpenApiVersion"].(string); ok && version != "" {
			document["openapi"] = version
		} else {
			document["swagger"] = "2.0"
		}
		if err := s.editRESTDefinition(m, document); err != nil {
			return err
		}
		api["Body"], hashed = document, document
	}
	if err := s.add(m.id, "AWS::ApiGateway::RestApi", api, m.attrs); err != nil {
		return err
	}
	deploymentID := m.id + "Deployment" + digest10(hashed)
	deployment := Object{"RestApiId": ref(m.id), "Description": "RestApi deployment id: " + digest(hashed)}
	if m.props["OpenApiVersion"] == nil {
		// Without OpenApiVersion, SAM's deployment also creates a stage called Stage.
		deployment["StageName"] = "Stage"
	}
	if err := s.add(deploymentID, "AWS::ApiGateway::Deployment", deployment, passthrough(m.attrs)); err != nil {
		return err
	}
	stage := Object{"RestApiId": ref(m.id), "DeploymentId": ref(deploymentID), "StageName": stageName}
	for key, to := range map[string]string{"CacheClusterEnabled": "CacheClusterEnabled", "CacheClusterSize": "CacheClusterSize", "Variables": "Variables",
		"MethodSettings": "MethodSettings", "AccessLogSetting": "AccessLogSetting", "CanarySetting": "CanarySetting", "TracingEnabled": "TracingEnabled"} {
		if v := m.props[key]; v != nil {
			stage[to] = v
		}
	}
	if tags := tagList(m.props["Tags"]); len(tags) > 0 {
		stage["Tags"] = tags
	}
	stageID := stageLogicalID(m.id, stageName)
	if err := s.add(stageID, "AWS::ApiGateway::Stage", stage, passthrough(m.attrs)); err != nil {
		return err
	}
	if err := s.usagePlan(m, stageID); err != nil {
		return err
	}
	return s.domain(m, stageID, false)
}

func passthrough(attrs Object) Object {
	return pick(attrs, passAttributes...)
}

func (s *sam) emitHTTP(m *apiModel) error {
	if err := checkProperties(m.id, "AWS::Serverless::HttpApi", m.props, httpAPIProperties...); err != nil {
		return err
	}
	if m.props["DefinitionBody"] != nil && m.props["DefinitionUri"] != nil {
		return samError(m.id, "Specify either 'DefinitionUri' or 'DefinitionBody' property and not both.")
	}
	api := Object{}
	for _, key := range []string{"Description", "DisableExecuteApiEndpoint", "FailOnWarnings", "CorsConfiguration"} {
		if v := m.props[key]; v != nil {
			api[key] = v
		}
	}
	switch {
	case m.props["DefinitionBody"] != nil:
		api["Body"] = m.props["DefinitionBody"]
	case m.props["DefinitionUri"] != nil:
		location, err := definitionLocation(m.id, m.props)
		if err != nil {
			return err
		}
		api["BodyS3Location"] = location
	default:
		api["Body"] = Object{"openapi": "3.0.1", "info": Object{"version": "1.0", "title": ref("AWS::StackName")}, "paths": m.paths}
	}
	if tags := m.props["Tags"]; tags != nil {
		api["Tags"] = tags
	}
	if err := s.add(m.id, "AWS::ApiGatewayV2::Api", api, m.attrs); err != nil {
		return err
	}
	stageName := m.props["StageName"]
	stageID := m.id + "ApiGatewayDefaultStage"
	if stageName == nil || stageName == "$default" {
		stageName = "$default"
	} else {
		stageID = stageLogicalID(m.id, stageName)
	}
	stage := Object{"ApiId": ref(m.id), "StageName": stageName, "AutoDeploy": true}
	for key, to := range map[string]string{"StageVariables": "StageVariables", "AccessLogSettings": "AccessLogSettings",
		"DefaultRouteSettings": "DefaultRouteSettings", "RouteSettings": "RouteSettings", "Tags": "Tags", "Description": "Description"} {
		if v := m.props[key]; v != nil {
			stage[to] = v
		}
	}
	if err := s.add(stageID, "AWS::ApiGatewayV2::Stage", stage, passthrough(m.attrs)); err != nil {
		return err
	}
	return s.domain(m, stageID, true)
}

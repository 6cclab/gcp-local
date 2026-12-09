package providers

import (
	"context"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const apiGatewayV2 = "apigatewayv2"

func apiV2Nested(in, props Object, key, fields string) {
	if value, ok := props[key].(Object); ok {
		in[strings.ToLower(key[:1])+key[1:]] = apiFields(value, fields)
	}
}

func apiV2Tags(ctx context.Context, c Client, path string, old, next Object) error {
	added, removed := tagChanges(old, next)
	resource := "arn:aws:apigateway:" + protocol.CallerFrom(ctx).Region + "::" + path
	if len(removed) > 0 {
		if _, err := c.Call(ctx, apiGatewayV2, "UntagResource", Object{"resourceArn": resource, "tagKeys": removed}); err != nil {
			return err
		}
	}
	if len(added) > 0 {
		_, err := c.Call(ctx, apiGatewayV2, "TagResource", Object{"resourceArn": resource, "tags": added})
		return err
	}
	return nil
}

func apiV2Definition(ctx context.Context, c Client, props Object) (Object, error) {
	// The v2 S3 location spells Etag differently from the REST API resource.
	if loc, ok := props["BodyS3Location"].(Object); ok && loc["Etag"] != nil {
		props, loc = maps.Clone(props), maps.Clone(loc)
		loc["ETag"] = loc["Etag"]
		props["BodyS3Location"] = loc
	}
	in, err := apiDefinition(ctx, c, props)
	if err != nil {
		return nil, err
	}
	delete(in, "failonwarnings")
	in["failOnWarnings"] = props["FailOnWarnings"]
	in["basepath"] = props["BasePath"]
	return in, nil
}

func apiV2Settings(props Object) Object {
	in := apiFields(props, "ApiKeySelectionExpression Description DisableExecuteApiEndpoint DisableSchemaValidation IpAddressType Name RouteSelectionExpression Version")
	apiV2Nested(in, props, "CorsConfiguration", "AllowCredentials AllowHeaders AllowMethods AllowOrigins ExposeHeaders MaxAge")
	return in
}

func apiV2API() Provider {
	target := func(s State, _ Object) Object { return Object{"apiId": s.Ref} }
	p := operation{service: apiGatewayV2, read: "GetApi", remove: "DeleteApi", name: "Name", target: target}.provider()
	p.ReplaceOn = []string{"ProtocolType"}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		definition, err := apiV2Definition(ctx, c, props)
		if err != nil {
			return State{}, err
		}
		settings := apiV2Settings(props)
		var out Object
		if definition["body"] != nil {
			out, err = c.Call(ctx, apiGatewayV2, "ImportApi", definition)
		} else {
			settings["name"] = name
			settings["tags"] = tags(props["Tags"])
			maps.Copy(settings, apiFields(props, "ProtocolType Target RouteKey CredentialsArn"))
			out, err = c.Call(ctx, apiGatewayV2, "CreateApi", settings)
		}
		if err != nil {
			return State{}, err
		}
		id := str(out, "apiId")
		s := state(name, id, Object{
			"ApiId": id, "ApiEndpoint": out["apiEndpoint"], "ExecuteApiArn": arn(ctx, "execute-api", id),
		})
		if definition["body"] == nil {
			return s, nil
		}
		if len(settings) > 0 {
			settings["apiId"] = id
			if _, err := c.Call(ctx, apiGatewayV2, "UpdateApi", settings); err != nil {
				return s, err
			}
		}
		return s, apiV2Tags(ctx, c, "/apis/"+id, nil, props)
	}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		fields := "Body BodyS3Location BasePath FailOnWarnings"
		reimported := false
		if !equal(pick(old, fields), pick(next, fields)) {
			in, err := apiV2Definition(ctx, c, next)
			if err != nil {
				return s, err
			}
			if in["body"] != nil {
				in["apiId"] = s.Ref
				if _, err := c.Call(ctx, apiGatewayV2, "ReimportApi", in); err != nil {
					return s, err
				}
				reimported = true
			}
		}
		in := apiV2Settings(next)
		before := apiV2Settings(old)
		if in["corsConfiguration"] == nil && before["corsConfiguration"] != nil && !reimported {
			if _, err := c.Call(ctx, apiGatewayV2, "DeleteCorsConfiguration", target(s, next)); err != nil {
				return s, err
			}
		}
		if in["disableExecuteApiEndpoint"] == nil && before["disableExecuteApiEndpoint"] != nil {
			in["disableExecuteApiEndpoint"] = false
		}
		if reimported || !equal(before, in) {
			in["apiId"] = s.Ref
			if _, err := c.Call(ctx, apiGatewayV2, "UpdateApi", in); err != nil {
				return s, err
			}
		}
		return s, apiV2Tags(ctx, c, "/apis/"+s.Ref, old, next)
	}
	return p
}

// API Gateway v2 uses PATCH requests with named fields.
func apiV2Resource(kind, key, attr, parents, fields string, settings func(Object) Object) Provider {
	target := func(s State, props Object) Object {
		in := apiFields(props, parents)
		in[key] = s.Ref
		return in
	}
	build := func(_ context.Context, _ string, props Object) Object {
		in := apiFields(props, parents+" "+fields)
		if settings != nil {
			maps.Copy(in, settings(props))
		}
		return in
	}
	p := operation{service: apiGatewayV2, create: "Create" + kind, read: "Get" + kind, update: "Update" + kind, remove: "Delete" + kind,
		build: build, target: target, result: apiResult(key, attr),
	}.provider()
	p.ReplaceOn = strings.Fields(parents)
	return p
}

func apiV2Route() Provider {
	p := apiV2Resource("Route", "routeId", "RouteId", "ApiId",
		"ApiKeyRequired AuthorizationScopes AuthorizationType AuthorizerId ModelSelectionExpression OperationName RequestModels RequestParameters RouteKey RouteResponseSelectionExpression Target", nil)
	update := p.Update
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		next = maps.Clone(next)
		for key, fallback := range (Object{"AuthorizationType": "NONE", "AuthorizationScopes": []string{}, "AuthorizerId": "", "Target": "", "ApiKeyRequired": false}) {
			if next[key] == nil && old[key] != nil {
				next[key] = fallback
			}
		}
		return update(ctx, c, s, old, next)
	}
	return p
}

func apiV2Integration() Provider {
	return apiV2Resource("Integration", "integrationId", "IntegrationId", "ApiId",
		"ConnectionId ConnectionType ContentHandlingStrategy CredentialsArn Description IntegrationMethod IntegrationSubtype IntegrationType IntegrationUri PassthroughBehavior PayloadFormatVersion RequestParameters RequestTemplates ResponseParameters TemplateSelectionExpression TimeoutInMillis",
		func(props Object) Object {
			in := Object{}
			apiV2Nested(in, props, "TlsConfig", "ServerNameToVerify")
			return in
		})
}

func apiV2Authorizer() Provider {
	return apiV2Resource("Authorizer", "authorizerId", "AuthorizerId", "ApiId",
		"AuthorizerCredentialsArn AuthorizerPayloadFormatVersion AuthorizerResultTtlInSeconds AuthorizerType AuthorizerUri EnableSimpleResponses IdentitySource IdentityValidationExpression Name",
		func(props Object) Object {
			in := Object{}
			apiV2Nested(in, props, "JwtConfiguration", "Audience Issuer")
			return in
		})
}

func apiV2IntegrationResponse() Provider {
	return apiV2Resource("IntegrationResponse", "integrationResponseId", "IntegrationResponseId", "ApiId IntegrationId",
		"ContentHandlingStrategy IntegrationResponseKey ResponseParameters ResponseTemplates TemplateSelectionExpression", nil)
}

func apiV2RouteResponse() Provider {
	return apiV2Resource("RouteResponse", "routeResponseId", "RouteResponseId", "ApiId RouteId",
		"ModelSelectionExpression ResponseModels ResponseParameters RouteResponseKey", func(props Object) Object {
			in := Object{}
			if params, ok := props["ResponseParameters"].(Object); ok {
				converted := Object{}
				for key, value := range params {
					if constraint, ok := value.(Object); ok {
						converted[key] = apiFields(constraint, "Required")
					}
				}
				in["responseParameters"] = converted
			}
			return in
		})
}

func apiV2Stage() Provider {
	const routeFields = "DataTraceEnabled DetailedMetricsEnabled LoggingLevel ThrottlingBurstLimit ThrottlingRateLimit"
	p := apiV2Resource("Stage", "stageName", "", "ApiId", "AutoDeploy ClientCertificateId DeploymentId Description StageName StageVariables",
		func(props Object) Object {
			in := Object{"tags": tags(props["Tags"])}
			apiV2Nested(in, props, "AccessLogSettings", "DestinationArn Format")
			apiV2Nested(in, props, "DefaultRouteSettings", routeFields)
			if settings, ok := props["RouteSettings"].(Object); ok {
				routes := Object{}
				for key, value := range settings {
					if route, ok := value.(Object); ok {
						routes[key] = apiFields(route, routeFields)
					}
				}
				in["routeSettings"] = routes
			}
			return in
		})
	p.NameProperty = "StageName"
	p.ReplaceOn = []string{"ApiId", "StageName"}
	update := p.Update
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		in := maps.Clone(next)
		for key, fallback := range (Object{"AutoDeploy": false, "StageVariables": Object{}, "RouteSettings": Object{}, "DefaultRouteSettings": Object{}, "Description": ""}) {
			if in[key] == nil && old[key] != nil {
				in[key] = fallback
			}
		}
		if equal(old["DeploymentId"], next["DeploymentId"]) {
			delete(in, "DeploymentId")
		} else if next["DeploymentId"] == nil && next["AutoDeploy"] != true {
			in["DeploymentId"] = ""
		}
		if _, err := update(ctx, c, s, old, in); err != nil {
			return s, err
		}
		if next["AccessLogSettings"] == nil && old["AccessLogSettings"] != nil {
			if _, err := c.Call(ctx, apiGatewayV2, "DeleteAccessLogSettings", Object{"apiId": next["ApiId"], "stageName": s.Ref}); err != nil {
				return s, err
			}
		}
		return s, apiV2Tags(ctx, c, "/apis/"+str(next, "ApiId")+"/stages/"+s.Ref, old, next)
	}
	return p
}

func apiV2DomainName() Provider {
	p := operation{
		service: apiGatewayV2, create: "CreateDomainName", read: "GetDomainName", update: "UpdateDomainName", remove: "DeleteDomainName",
		name: "DomainName",
		build: func(_ context.Context, name string, props Object) Object {
			in := apiFields(props, "RoutingMode")
			in["domainName"] = name
			in["tags"] = tags(props["Tags"])
			apiV2Nested(in, props, "MutualTlsAuthentication", "TruststoreUri TruststoreVersion")
			if items, ok := props["DomainNameConfigurations"].([]any); ok {
				configs := make([]Object, 0, len(items))
				for _, item := range items {
					if config, ok := item.(Object); ok {
						configs = append(configs, apiFields(config, "CertificateArn CertificateName EndpointType IpAddressType OwnershipVerificationCertificateArn SecurityPolicy"))
					}
				}
				in["domainNameConfigurations"] = configs
			}
			return in
		},
		target: func(s State, _ Object) Object { return Object{"domainName": s.Ref} },
		result: func(_ context.Context, name string, _, out Object) State {
			return state(name, str(out, "domainName"), Object{
				"DomainNameArn":        out["domainNameArn"],
				"RegionalDomainName":   nested(out, "domainNameConfigurations.0.apiGatewayDomainName"),
				"RegionalHostedZoneId": nested(out, "domainNameConfigurations.0.hostedZoneId"),
			})
		},
	}.provider()
	update := p.Update
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		if _, err := update(ctx, c, s, old, next); err != nil {
			return s, err
		}
		return s, apiV2Tags(ctx, c, "/domainnames/"+s.Ref, old, next)
	}
	return p
}

func apiV2Mapping() Provider {
	return apiV2Resource("ApiMapping", "apiMappingId", "ApiMappingId", "DomainName", "ApiId Stage", func(props Object) Object {
		return Object{"apiMappingKey": str(props, "ApiMappingKey")}
	})
}

func apiV2Deployment() Provider {
	p := apiV2Resource("Deployment", "deploymentId", "DeploymentId", "ApiId", "Description StageName", nil)
	stageTarget := func(props Object) Object { return apiFields(props, "ApiId StageName") }
	previous := func(ctx context.Context, c Client, props Object) (Object, error) {
		if str(props, "StageName") == "" {
			return nil, nil
		}
		out, err := c.Call(ctx, apiGatewayV2, "GetStage", stageTarget(props))
		if err != nil {
			return nil, err
		}
		return Object{"PreviousDeploymentId": str(out, "deploymentId")}, nil
	}
	detach := func(ctx context.Context, c Client, s State, props Object) error {
		if str(props, "StageName") == "" {
			return nil
		}
		in := stageTarget(props)
		out, err := c.Call(ctx, apiGatewayV2, "GetStage", in)
		if apiErrorCode(err, "NotFoundException") {
			return nil
		}
		if err != nil || str(out, "deploymentId") != s.Ref {
			return err
		}
		id := str(s.Extra, "PreviousDeploymentId")
		if id != "" {
			_, err := c.Call(ctx, apiGatewayV2, "GetDeployment", Object{"apiId": props["ApiId"], "deploymentId": id})
			if apiErrorCode(err, "NotFoundException") {
				id = ""
			} else if err != nil {
				return err
			}
		}
		in["deploymentId"] = id
		_, err = c.Call(ctx, apiGatewayV2, "UpdateStage", in)
		return err
	}
	create, remove := p.Create, p.Delete
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		extra, err := previous(ctx, c, props)
		if err != nil {
			return State{}, err
		}
		s, err := create(ctx, c, name, props)
		s.Extra = extra
		return s, err
	}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		if !equal(old["Description"], next["Description"]) {
			in := Object{"apiId": next["ApiId"], "deploymentId": s.Ref, "description": str(next, "Description")}
			if _, err := c.Call(ctx, apiGatewayV2, "UpdateDeployment", in); err != nil {
				return s, err
			}
		}
		if equal(old["StageName"], next["StageName"]) {
			return s, nil
		}
		extra, err := previous(ctx, c, next)
		if err != nil {
			return s, err
		}
		if extra != nil {
			in := stageTarget(next)
			in["deploymentId"] = s.Ref
			if _, err := c.Call(ctx, apiGatewayV2, "UpdateStage", in); err != nil {
				return s, err
			}
		}
		if err := detach(ctx, c, s, old); err != nil {
			return s, err
		}
		s.Extra = extra
		return s, nil
	}
	p.Delete = func(ctx context.Context, c Client, s State, props Object) error {
		if err := detach(ctx, c, s, props); err != nil {
			return err
		}
		return remove(ctx, c, s, props)
	}
	return p
}

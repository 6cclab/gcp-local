package providers

import (
	"context"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
)

func apiMethod() Provider {
	target := func(_ State, p Object) Object { return apiFields(p, "RestApiId ResourceId HttpMethod") }
	settings := func(p Object) Object {
		return apiFields(p, "ApiKeyRequired AuthorizationScopes AuthorizationType AuthorizerId OperationName RequestModels RequestParameters RequestValidatorId")
	}
	p := operation{service: apiGateway, create: "PutMethod", read: "GetMethod", remove: "DeleteMethod", target: target,
		build: func(_ context.Context, _ string, p Object) Object {
			in := settings(p)
			maps.Copy(in, target(State{}, p))
			return in
		},
		result: func(_ context.Context, _ string, p, _ Object) State {
			id := str(p, "RestApiId") + "|" + str(p, "ResourceId") + "|" + strings.ToUpper(str(p, "HttpMethod"))
			return state(id, id, nil)
		},
	}.provider()
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, apiMethodChildren(ctx, c, target(s, props), props)
	}
	p.ReplaceOn = []string{"RestApiId", "ResourceId", "HttpMethod"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		in := target(s, next)
		if err := apiUpdate(ctx, c, "UpdateMethod", in, settings(old), settings(next)); err != nil {
			return s, err
		}
		return s, apiMethodChildren(ctx, c, in, next)
	}
	return p
}

func apiMethodChildren(ctx context.Context, c Client, target, props Object) error {
	live, err := c.Call(ctx, apiGateway, "GetMethod", target)
	if err != nil {
		return err
	}
	if err := apiResponses(ctx, c, target, "MethodResponse", live["methodResponses"], props["MethodResponses"], "ResponseModels ResponseParameters"); err != nil {
		return err
	}

	integration, _ := props["Integration"].(Object)
	current, _ := live["methodIntegration"].(Object)
	if integration == nil {
		if current == nil {
			return nil
		}
		_, err := c.Call(ctx, apiGateway, "DeleteIntegration", target)
		return err
	}
	in := apiFields(integration, "Type Uri Credentials IntegrationHttpMethod RequestParameters RequestTemplates PassthroughBehavior CacheNamespace CacheKeyParameters ContentHandling TimeoutInMillis ConnectionType ConnectionId")
	maps.Copy(in, target)
	if _, err := c.Call(ctx, apiGateway, "PutIntegration", in); err != nil {
		return err
	}
	return apiResponses(ctx, c, target, "IntegrationResponse", current["integrationResponses"], integration["IntegrationResponses"], "ContentHandling SelectionPattern ResponseParameters ResponseTemplates")
}

func apiResponses(ctx context.Context, c Client, target Object, kind string, live, desired any, fields string) error {
	before, _ := live.(Object)
	items, _ := desired.([]any)
	after := Object{}
	for _, item := range items {
		props, _ := item.(Object)
		after[str(props, "StatusCode")] = apiFields(props, fields)
	}
	for _, code := range template.Keys(before) {
		if _, ok := after[code]; !ok {
			in := maps.Clone(target)
			in["statusCode"] = code
			if _, err := c.Call(ctx, apiGateway, "Delete"+kind, in); err != nil {
				return err
			}
		}
	}
	for _, code := range template.Keys(after) {
		next := after[code].(Object)
		in := maps.Clone(target)
		in["statusCode"] = code
		if old, ok := before[code].(Object); ok {
			old = maps.Clone(old)
			delete(old, "statusCode")
			if err := apiUpdate(ctx, c, "Update"+kind, in, old, next); err != nil {
				return err
			}
		} else {
			maps.Copy(in, next)
			if _, err := c.Call(ctx, apiGateway, "Put"+kind, in); err != nil {
				return err
			}
		}
	}
	return nil
}

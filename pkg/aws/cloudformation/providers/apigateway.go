package providers

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const apiGateway = "apigateway"

// apiFields converts structure members without changing keys in user-defined maps.
func apiFields(p Object, fields string) Object {
	in := Object{}
	for k, v := range pick(p, fields) {
		in[strings.ToLower(k[:1])+k[1:]] = v
	}
	return in
}

func apiPointer(key string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(key)
}

func apiPatch(op, path string, value any) Object {
	p := Object{"op": op, "path": path}
	if value != nil {
		p["value"] = jsonText(value)
	}
	return p
}

func apiPatches(path string, old, next any) []Object {
	if equal(old, next) {
		return nil
	}
	switch v := next.(type) {
	case Object:
		before, _ := old.(Object)
		var ops []Object
		for _, key := range template.Keys(before) {
			if _, ok := v[key]; !ok {
				ops = append(ops, apiPatch("remove", path+"/"+apiPointer(key), nil))
			}
		}
		for _, key := range template.Keys(v) {
			ops = append(ops, apiPatches(path+"/"+apiPointer(key), before[key], v[key])...)
		}
		return ops
	case []any:
		ops := []Object{apiPatch("remove", path, nil)}
		for _, item := range v {
			ops = append(ops, apiPatch("add", path, item))
		}
		return ops
	case nil:
		return []Object{apiPatch("remove", path, nil)}
	default:
		return []Object{apiPatch("replace", path, v)}
	}
}

func apiUpdate(ctx context.Context, c Client, action string, target, old, next Object, extra ...Object) error {
	ops := extra
	for _, k := range template.Keys(old) {
		if _, ok := next[k]; !ok {
			ops = append(ops, apiPatch("remove", "/"+apiPointer(k), nil))
		}
	}
	for _, k := range template.Keys(next) {
		ops = append(ops, apiPatches("/"+apiPointer(k), old[k], next[k])...)
	}
	if len(ops) == 0 {
		return nil
	}
	in := maps.Clone(target)
	in["patchOperations"] = ops
	_, err := c.Call(ctx, apiGateway, action, in)
	return err
}

func apiTags(ctx context.Context, c Client, path string, old, next Object) error {
	added, removed := tagChanges(old, next)
	resource := "arn:aws:apigateway:" + protocol.CallerFrom(ctx).Region + "::" + path
	if len(removed) > 0 {
		if _, err := c.Call(ctx, apiGateway, "UntagResource", Object{"resourceArn": resource, "tagKeys": removed}); err != nil {
			return err
		}
	}
	if len(added) > 0 {
		_, err := c.Call(ctx, apiGateway, "TagResource", Object{"resourceArn": resource, "tags": added})
		return err
	}
	return nil
}

func apiResult(refField, attr string) func(context.Context, string, Object, Object) State {
	return func(_ context.Context, name string, _, out Object) State {
		ref := str(out, refField)
		if attr == "" {
			return state(name, ref, nil)
		}
		return state(name, ref, Object{attr: ref})
	}
}

func apiChildTarget(key string) func(State, Object) Object {
	return func(s State, props Object) Object {
		return Object{"restApiId": props["RestApiId"], key: s.Ref}
	}
}

func apiRestSettings(props Object) Object {
	in := apiFields(props, "Name Description Version BinaryMediaTypes DisableExecuteApiEndpoint MinimumCompressionSize")
	if v, ok := props["ApiKeySourceType"]; ok {
		in["apiKeySource"] = v
	}
	if v, ok := props["Policy"]; ok {
		in["policy"] = jsonText(v)
	}
	if cfg, ok := props["EndpointConfiguration"].(Object); ok {
		in["endpointConfiguration"] = apiFields(cfg, "Types VpcEndpointIds IpAddressType")
	}
	return in
}

func apiDefinition(ctx context.Context, c Client, props Object) (Object, error) {
	in := Object{}
	if loc, ok := props["BodyS3Location"].(Object); ok {
		out, err := c.Call(ctx, "s3", "GetObject", Object{"Bucket": loc["Bucket"], "Key": loc["Key"], "VersionId": loc["Version"]})
		if err != nil {
			return nil, err
		}
		if etag := str(loc, "ETag"); etag != "" && strings.Trim(etag, "\"") != strings.Trim(str(out, "ETag"), "\"") {
			return nil, fmt.Errorf("OpenAPI object %s/%s does not match ETag %s", str(loc, "Bucket"), str(loc, "Key"), etag)
		}
		body, err := base64.StdEncoding.DecodeString(str(out, "Body"))
		if err != nil {
			return nil, err
		}
		in["body"] = string(body)
	} else if v, ok := props["Body"]; ok {
		in["body"] = jsonText(v)
	}
	if v, ok := props["FailOnWarnings"]; ok {
		in["failonwarnings"] = v
	}
	if params, ok := props["Parameters"]; ok {
		in["parameters"] = params
	}
	return in, nil
}

func restAPI() Provider {
	target := func(s State, _ Object) Object { return Object{"restApiId": s.Ref} }
	p := operation{service: apiGateway, create: "CreateRestApi", read: "GetRestApi", remove: "DeleteRestApi", name: "Name", target: target}.provider()
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		definition, err := apiDefinition(ctx, c, props)
		if err != nil {
			return State{}, err
		}
		settings := apiRestSettings(props)
		var out Object
		if definition["body"] != nil {
			out, err = c.Call(ctx, apiGateway, "ImportRestApi", definition)
		} else {
			settings["name"] = name
			settings["tags"] = tags(props["Tags"])
			settings["cloneFrom"] = props["CloneFrom"]
			out, err = c.Call(ctx, apiGateway, "CreateRestApi", settings)
		}
		if err != nil {
			return State{}, err
		}
		id := str(out, "id")
		s := state(name, id, Object{"RestApiId": id, "RootResourceId": out["rootResourceId"]})
		if definition["body"] != nil {
			if err := apiUpdate(ctx, c, "UpdateRestApi", target(s, props), nil, settings); err != nil {
				return s, err
			}
			err = apiTags(ctx, c, "/restapis/"+id, nil, props)
		}
		return s, err
	}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		if !equal(pick(old, "Body BodyS3Location FailOnWarnings Mode Parameters"), pick(next, "Body BodyS3Location FailOnWarnings Mode Parameters")) {
			in, err := apiDefinition(ctx, c, next)
			if err != nil {
				return s, err
			}
			if in["body"] != nil {
				in["restApiId"] = s.Ref
				in["mode"] = next["Mode"]
				if _, err := c.Call(ctx, apiGateway, "PutRestApi", in); err != nil {
					return s, err
				}
			}
		}
		before, after := apiRestSettings(old), apiRestSettings(next)
		if after["apiKeySource"] == nil {
			after["apiKeySource"] = "HEADER"
		}
		if after["name"] == nil && before["name"] != nil {
			after["name"] = s.Name
		}
		if err := apiUpdate(ctx, c, "UpdateRestApi", target(s, next), before, after); err != nil {
			return s, err
		}
		return s, apiTags(ctx, c, "/restapis/"+s.Ref, old, next)
	}
	return p
}

func apiResource() Provider {
	return operation{service: apiGateway, create: "CreateResource", read: "GetResource", remove: "DeleteResource",
		build: func(_ context.Context, _ string, p Object) Object {
			return apiFields(p, "RestApiId ParentId PathPart")
		},
		target: apiChildTarget("resourceId"), result: apiResult("id", "ResourceId"),
	}.provider()
}

func apiAuthorizer() Provider {
	settings := func(p Object) Object {
		return apiFields(p, "Name Type AuthType AuthorizerCredentials AuthorizerResultTtlInSeconds AuthorizerUri IdentitySource IdentityValidationExpression ProviderARNs")
	}
	return apiConfigResource("Authorizer", "authorizerId", "AuthorizerId", "id", "", "RestApiId", settings)
}

func apiModel() Provider {
	settings := func(p Object) Object {
		in := apiFields(p, "Name ContentType Description")
		if schema, ok := p["Schema"]; ok {
			in["schema"] = jsonText(schema)
		}
		return in
	}
	return apiConfigResource("Model", "modelName", "", "name", "Name", "RestApiId Name ContentType", settings)
}

func apiRequestValidator() Provider {
	settings := func(p Object) Object {
		return apiFields(p, "Name ValidateRequestBody ValidateRequestParameters")
	}
	return apiConfigResource("RequestValidator", "requestValidatorId", "RequestValidatorId", "id", "Name", "RestApiId Name", settings)
}

func apiConfigResource(kind, key, attr, refField, nameProperty, replace string, settings func(Object) Object) Provider {
	target := apiChildTarget(key)
	p := operation{service: apiGateway, create: "Create" + kind, read: "Get" + kind, remove: "Delete" + kind,
		build: func(_ context.Context, name string, p Object) Object {
			in := settings(p)
			if nameProperty != "" && in["name"] == nil {
				in["name"] = name
				if kind == "Model" {
					in["name"] = strings.ReplaceAll(name, "-", "")
				}
			}
			in["restApiId"] = p["RestApiId"]
			return in
		},
		target: target, result: apiResult(refField, attr),
	}.provider()
	p.ReplaceOn = strings.Fields(replace)
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		return s, apiUpdate(ctx, c, "Update"+kind, target(s, next), settings(old), settings(next))
	}
	return p
}

func apiGatewayResponse() Provider {
	target := func(_ State, p Object) Object { return apiFields(p, "RestApiId ResponseType") }
	put := func(ctx context.Context, c Client, s State, p Object) (State, error) {
		in := apiFields(p, "RestApiId ResponseType StatusCode ResponseParameters ResponseTemplates")
		_, err := c.Call(ctx, apiGateway, "PutGatewayResponse", in)
		return s, err
	}
	p := operation{service: apiGateway, read: "GetGatewayResponse", remove: "DeleteGatewayResponse", target: target}.provider()
	p.ReplaceOn = []string{"RestApiId", "ResponseType"}
	p.Create = func(ctx context.Context, c Client, name string, p Object) (State, error) {
		id := str(p, "RestApiId") + ":" + str(p, "ResponseType")
		s, err := put(ctx, c, state(name, id, Object{"Id": id}), p)
		if err != nil {
			return State{}, err
		}
		return s, nil
	}
	p.Update = func(ctx context.Context, c Client, s State, _, p Object) (State, error) {
		return put(ctx, c, s, p)
	}
	return p
}

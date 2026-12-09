package providers

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func stageSettings(p Object) Object {
	in := apiFields(p, "CacheClusterEnabled CacheClusterSize ClientCertificateId DeploymentId Description DocumentationVersion TracingEnabled Variables")
	if access, ok := p["AccessLogSetting"].(Object); ok {
		in["accessLogSettings"] = apiFields(access, "DestinationArn Format")
	}
	if canary, ok := p["CanarySetting"].(Object); ok {
		in["canarySettings"] = apiFields(canary, "DeploymentId PercentTraffic StageVariableOverrides UseStageCache")
	}
	return in
}

func stageMethodPatches(old, next Object) []Object {
	fields := [][2]string{
		{"MetricsEnabled", "metrics/enabled"}, {"LoggingLevel", "logging/loglevel"},
		{"DataTraceEnabled", "logging/dataTrace"}, {"ThrottlingBurstLimit", "throttling/burstLimit"},
		{"ThrottlingRateLimit", "throttling/rateLimit"}, {"CachingEnabled", "caching/enabled"},
		{"CacheTtlInSeconds", "caching/ttlInSeconds"}, {"CacheDataEncrypted", "caching/dataEncrypted"},
	}
	settings := func(p Object) Object {
		out := Object{}
		items, _ := p["MethodSettings"].([]any)
		for _, item := range items {
			cfg, _ := item.(Object)
			path := apiPointer(str(cfg, "ResourcePath")) + "/" + str(cfg, "HttpMethod")
			// CloudFormation also accepts resource paths already escaped as JSON pointers.
			path = strings.ReplaceAll(path, "~01", "~1")
			out[path] = cfg
		}
		return out
	}
	before, after := settings(old), settings(next)
	var ops []Object
	for _, path := range template.Keys(before) {
		if after[path] == nil {
			ops = append(ops, apiPatch("remove", "/"+path, nil))
		}
	}
	for _, path := range template.Keys(after) {
		old, _ := before[path].(Object)
		next := after[path].(Object)
		for _, field := range fields {
			ops = append(ops, apiPatches("/"+path+"/"+field[1], old[field[0]], next[field[0]])...)
		}
	}
	return ops
}

func apiStage() Provider {
	target := apiChildTarget("stageName")
	p := operation{service: apiGateway, create: "CreateStage", read: "GetStage", remove: "DeleteStage",
		build: func(_ context.Context, name string, p Object) Object {
			in := stageSettings(p)
			stage := str(p, "StageName")
			if stage == "" {
				stage = strings.ReplaceAll(name, "-", "_")
			}
			in["stageName"] = stage
			in["restApiId"] = p["RestApiId"]
			in["tags"] = tags(p["Tags"])
			return in
		},
		target: target, result: apiResult("stageName", ""),
	}.provider()
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, apiUpdate(ctx, c, "UpdateStage", target(s, props), nil, nil, stageMethodPatches(nil, props)...)
	}
	p.ReplaceOn = []string{"RestApiId", "StageName"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		if err := apiUpdate(ctx, c, "UpdateStage", target(s, next), stageSettings(old), stageSettings(next), stageMethodPatches(old, next)...); err != nil {
			return s, err
		}
		return s, apiTags(ctx, c, "/restapis/"+str(next, "RestApiId")+"/stages/"+s.Ref, old, next)
	}
	return p
}

func apiDeployment() Provider {
	target := apiChildTarget("deploymentId")
	p := operation{service: apiGateway, create: "CreateDeployment", read: "GetDeployment", remove: "DeleteDeployment", target: target,
		build: func(_ context.Context, _ string, p Object) Object {
			in := apiFields(p, "Description RestApiId StageName")
			if canary, ok := p["DeploymentCanarySettings"].(Object); ok {
				in["canarySettings"] = apiFields(canary, "PercentTraffic StageVariableOverrides UseStageCache")
			}
			return in
		},
		result: apiResult("id", "DeploymentId"),
	}.provider()
	create, remove := p.Create, p.Delete
	stageTarget := func(p Object) Object { return apiFields(p, "RestApiId StageName") }
	capture := func(ctx context.Context, c Client, props Object) (Object, error) {
		if str(props, "StageName") == "" {
			return nil, nil
		}
		out, err := c.Call(ctx, apiGateway, "GetStage", stageTarget(props))
		if apiErrorCode(err, "NotFoundException") {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return Object{"PreviousDeploymentId": out["deploymentId"]}, nil
	}
	configure := func(ctx context.Context, c Client, s State, old, next Object) error {
		if str(next, "StageName") == "" {
			return nil
		}
		before, _ := old["StageDescription"].(Object)
		after, _ := next["StageDescription"].(Object)
		before, after = deploymentStageMethods(before), deploymentStageMethods(after)
		from, to := stageSettings(before), stageSettings(after)
		if canary, ok := next["DeploymentCanarySettings"].(Object); ok && to["canarySettings"] == nil {
			to["canarySettings"] = apiFields(canary, "PercentTraffic StageVariableOverrides UseStageCache")
		}
		to["deploymentId"] = s.Ref
		if err := apiUpdate(ctx, c, "UpdateStage", stageTarget(next), from, to, stageMethodPatches(before, after)...); err != nil {
			return err
		}
		return apiTags(ctx, c, "/restapis/"+str(next, "RestApiId")+"/stages/"+str(next, "StageName"), before, after)
	}
	detach := func(ctx context.Context, c Client, s State, props Object) error {
		if str(props, "StageName") == "" {
			return nil
		}
		in := stageTarget(props)
		out, err := c.Call(ctx, apiGateway, "GetStage", in)
		if apiErrorCode(err, "NotFoundException") {
			return nil
		}
		if err != nil || str(out, "deploymentId") != s.Ref {
			return err
		}
		if previous := str(s.Extra, "PreviousDeploymentId"); previous != "" {
			_, err := c.Call(ctx, apiGateway, "GetDeployment", Object{"restApiId": props["RestApiId"], "deploymentId": previous})
			if err == nil {
				return apiUpdate(ctx, c, "UpdateStage", in, nil, Object{"deploymentId": previous})
			}
			if !apiErrorCode(err, "NotFoundException") {
				return err
			}
		}
		_, err = c.Call(ctx, apiGateway, "DeleteStage", in)
		return err
	}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		previous, err := capture(ctx, c, props)
		if err != nil {
			return State{}, err
		}
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		s.Extra = previous
		return s, configure(ctx, c, s, nil, props)
	}
	p.ReplaceOn = []string{"RestApiId", "DeploymentCanarySettings"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		if err := apiUpdate(ctx, c, "UpdateDeployment", target(s, next), apiFields(old, "Description"), apiFields(next, "Description")); err != nil {
			return s, err
		}
		before := old
		previous := s.Extra
		if !equal(old["StageName"], next["StageName"]) {
			before = nil
			var err error
			previous, err = capture(ctx, c, next)
			if err != nil {
				return s, err
			}
			if str(next, "StageName") != "" {
				in := stageTarget(next)
				in["deploymentId"] = s.Ref
				if _, err := c.Call(ctx, apiGateway, "CreateStage", in); err != nil && !apiErrorCode(err, "ConflictException") {
					return s, err
				}
			}
		}
		if err := configure(ctx, c, s, before, next); err != nil {
			return s, err
		}
		if before == nil {
			if err := detach(ctx, c, s, old); err != nil {
				return s, err
			}
			s.Extra = previous
		}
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

// Deployment stage descriptions also support default settings outside MethodSettings.
func deploymentStageMethods(props Object) Object {
	defaults := pick(props, "CacheDataEncrypted CacheTtlInSeconds CachingEnabled DataTraceEnabled LoggingLevel MetricsEnabled ThrottlingBurstLimit ThrottlingRateLimit")
	if len(defaults) == 0 {
		return props
	}
	defaults["ResourcePath"] = "*"
	defaults["HttpMethod"] = "*"
	items, _ := props["MethodSettings"].([]any)
	next := maps.Clone(props)
	next["MethodSettings"] = append([]any{defaults}, items...)
	return next
}

func apiErrorCode(err error, code string) bool {
	var e *protocol.Error
	return errors.As(err, &e) && e.Code == code
}

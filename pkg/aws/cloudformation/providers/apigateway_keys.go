package providers

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
)

func apiKey() Provider {
	target := func(s State, _ Object) Object { return Object{"apiKey": s.Ref, "includeValue": true} }
	settings := func(p Object) Object {
		return apiFields(p, "Description Enabled CustomerId")
	}
	p := operation{service: apiGateway, create: "CreateApiKey", read: "GetApiKey", remove: "DeleteApiKey", name: "Name",
		build: func(_ context.Context, name string, p Object) Object {
			in := settings(p)
			in["name"] = name
			in["tags"] = tags(p["Tags"])
			in["value"] = p["Value"]
			in["generateDistinctId"] = p["GenerateDistinctId"]
			// The API key representation uses a list of API/stage pairs.
			if entries, ok := p["StageKeys"].([]any); ok {
				keys := make([]string, 0, len(entries))
				for _, item := range entries {
					entry, _ := item.(Object)
					keys = append(keys, str(entry, "RestApiId")+"/"+str(entry, "StageName"))
				}
				in["stageKeys"] = keys
			}
			return in
		},
		target: target, result: apiResult("id", "APIKeyId"),
	}.provider()
	p.ReplaceOn = []string{"Name", "Value", "GenerateDistinctId"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		var ops []Object
		if !equal(old["StageKeys"], next["StageKeys"]) {
			ops = append(ops, apiPatch("remove", "/stageKeys", nil))
			items, _ := next["StageKeys"].([]any)
			for _, item := range items {
				m, _ := item.(Object)
				ops = append(ops, apiPatch("add", "/stageKeys", str(m, "RestApiId")+"/"+str(m, "StageName")))
			}
		}
		if err := apiUpdate(ctx, c, "UpdateApiKey", target(s, next), settings(old), settings(next), ops...); err != nil {
			return s, err
		}
		return s, apiTags(ctx, c, "/apikeys/"+s.Ref, old, next)
	}
	return p
}

func usagePlanStages(p Object) Object {
	items, _ := p["ApiStages"].([]any)
	out := Object{}
	for _, item := range items {
		stage, _ := item.(Object)
		in := apiFields(stage, "ApiId Stage")
		if throttle, ok := stage["Throttle"].(Object); ok {
			limits := Object{}
			for method, value := range throttle {
				cfg, _ := value.(Object)
				limits[method] = apiFields(cfg, "BurstLimit RateLimit")
			}
			in["throttle"] = limits
		}
		out[str(in, "apiId")+":"+str(in, "stage")] = in
	}
	return out
}

func apiUsagePlan() Provider {
	target := func(s State, _ Object) Object { return Object{"usagePlanId": s.Ref} }
	settings := func(p Object) Object {
		in := apiFields(p, "Description")
		if v, ok := p["UsagePlanName"]; ok {
			in["name"] = v
		}
		if quota, ok := p["Quota"].(Object); ok {
			in["quota"] = apiFields(quota, "Limit Offset Period")
		}
		if throttle, ok := p["Throttle"].(Object); ok {
			in["throttle"] = apiFields(throttle, "BurstLimit RateLimit")
		}
		return in
	}
	p := operation{service: apiGateway, create: "CreateUsagePlan", read: "GetUsagePlan", remove: "DeleteUsagePlan", name: "UsagePlanName",
		build: func(_ context.Context, name string, p Object) Object {
			in := settings(p)
			in["name"] = name
			in["tags"] = tags(p["Tags"])
			stages := usagePlanStages(p)
			items := make([]any, 0, len(stages))
			for _, key := range template.Keys(stages) {
				items = append(items, stages[key])
			}
			in["apiStages"] = items
			return in
		},
		target: target, result: apiResult("id", "Id"),
	}.provider()
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		var ops []Object
		before, after := usagePlanStages(old), usagePlanStages(next)
		for _, key := range template.Keys(before) {
			if after[key] == nil {
				ops = append(ops, apiPatch("remove", "/apiStages", key))
			}
		}
		for _, key := range template.Keys(after) {
			if equal(before[key], after[key]) {
				continue
			}
			stage := after[key].(Object)
			if before[key] == nil {
				ops = append(ops, apiPatch("add", "/apiStages", key))
			}
			var oldThrottle any
			if previous, ok := before[key].(Object); ok {
				oldThrottle = previous["throttle"]
			}
			ops = append(ops, apiPatches("/apiStages/"+apiPointer(key)+"/throttle", oldThrottle, stage["throttle"])...)
		}
		from, to := settings(old), settings(next)
		if to["name"] == nil {
			to["name"] = s.Name
		}
		if err := apiUpdate(ctx, c, "UpdateUsagePlan", target(s, next), from, to, ops...); err != nil {
			return s, err
		}
		return s, apiTags(ctx, c, "/usageplans/"+s.Ref, old, next)
	}
	return p
}

func apiUsagePlanKey() Provider {
	return operation{service: apiGateway, create: "CreateUsagePlanKey", read: "GetUsagePlanKey", remove: "DeleteUsagePlanKey",
		build:  func(_ context.Context, _ string, p Object) Object { return apiFields(p, "KeyId KeyType UsagePlanId") },
		target: func(_ State, p Object) Object { return apiFields(p, "KeyId UsagePlanId") },
		result: func(_ context.Context, name string, p, out Object) State {
			key := str(out, "id")
			return state(name, strings.Join([]string{key, str(p, "UsagePlanId")}, ":"), Object{"Id": key})
		},
	}.provider()
}

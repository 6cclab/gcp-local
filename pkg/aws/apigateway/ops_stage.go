package apigateway

import (
	"regexp"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func init() {
	for name, f := range map[string]opFunc{
		"CreateDeployment": createDeployment, "GetDeployment": getDeployment, "GetDeployments": getDeployments,
		"UpdateDeployment": updateDeployment, "DeleteDeployment": deleteDeployment,
		"CreateStage": createStage, "GetStage": getStage, "GetStages": getStages, "UpdateStage": updateStage,
		"DeleteStage": deleteStage, "FlushStageCache": flushStageCache, "FlushStageAuthorizersCache": flushStageAuthorizersCache,
		"GetSdk": getSdk,
	} {
		ops[name] = f
	}
}

// snapshotOf is what a deployment keeps of an API: everything a stage serves
// from, and nothing it doesn't (documentation).
func snapshotOf(api doc) doc {
	snap := clone(api)
	delete(snap, "_docparts")
	return snap
}

func deploymentOutput(d doc) doc { return public(d) }

func (s *Service) loadDeployment(st store, apiID, id string) (doc, error) {
	d, err := st.get("deployment", apiID, id)
	if err == errMissing {
		return nil, notFound("Invalid Deployment identifier specified")
	}
	return d, err
}

func createDeployment(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	methods := 0
	for _, r := range resources(api) {
		for name, m := range methodsOf(r.(map[string]any)) {
			methods++
			if obj(m.(map[string]any), "methodIntegration") == nil {
				return nil, badRequest("No integration defined for method")
			}
			_ = name
		}
	}
	if methods == 0 {
		return nil, badRequest("The REST API doesn't contain any methods")
	}
	stageName := str(in, "stageName")
	if stageName != "" {
		if err := checkStageName(stageName); err != nil {
			return nil, err
		}
	}
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	d := doc{"id": id, "createdDate": epoch(s.now()), "_snapshot": snapshotOf(api)}
	if v := str(in, "description"); v != "" {
		d["description"] = v
	}
	if err := st.put("deployment", str(api, "id"), id, d); err != nil {
		return nil, err
	}
	canary := obj(in, "canarySettings")
	if canary != nil && stageName == "" {
		return nil, badRequest("A canary deployment needs the name of an existing stage.")
	}
	if stageName != "" {
		stage, err := st.get("stage", str(api, "id"), stageName)
		switch err {
		case nil:
			if canary != nil {
				// The new deployment takes a share of the stage's traffic, and the
				// stage keeps serving the rest from its own deployment.
				settings, err := canarySettings(canary, id)
				if err != nil {
					return nil, err
				}
				stage["canarySettings"] = settings
			} else {
				stage["deploymentId"] = id
			}
			stage["lastUpdatedDate"] = epoch(s.now())
		case errMissing:
			if canary != nil {
				return nil, badRequest("A canary deployment needs the name of an existing stage.")
			}
			stage = newStage(s.now(), stageName, id, in)
			if v := str(in, "stageDescription"); v != "" {
				stage["description"] = v
			}
		default:
			return nil, err
		}
		if err := st.put("stage", str(api, "id"), stageName, stage); err != nil {
			return nil, err
		}
	}
	return deploymentOutput(d), nil
}

// canarySettings is a stage's canary for a deployment: the share of requests
// it takes, the stage variables it overrides, and whether it uses the stage's
// response cache.
func canarySettings(in doc, deploymentID string) (doc, error) {
	percent := num(in, "percentTraffic")
	if percent < 0 || percent > 100 {
		return nil, badRequest("Invalid canary percentTraffic %v: use a number from 0 to 100.", percent)
	}
	out := doc{"deploymentId": deploymentID, "percentTraffic": percent, "useStageCache": boolean(in, "useStageCache")}
	if overrides := obj(in, "stageVariableOverrides"); overrides != nil {
		out["stageVariableOverrides"] = overrides
	}
	return out, nil
}

func getDeployment(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := s.loadAPI(c, st, str(in, "restApiId")); err != nil {
		return nil, err
	}
	d, err := s.loadDeployment(st, str(in, "restApiId"), str(in, "deploymentId"))
	if err != nil {
		return nil, err
	}
	return deploymentOutput(d), nil
}

func getDeployments(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := s.loadAPI(c, st, str(in, "restApiId")); err != nil {
		return nil, err
	}
	all, err := st.list("deployment", str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	items := make([]doc, len(all))
	for i, d := range all {
		items[i] = deploymentOutput(d)
	}
	return listOutput(in, items)
}

func updateDeployment(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := s.loadAPI(c, st, str(in, "restApiId")); err != nil {
		return nil, err
	}
	d, err := s.loadDeployment(st, str(in, "restApiId"), str(in, "deploymentId"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(d, ops, patchSpec{Fields: map[string]bool{"description": true}}); err != nil {
		return nil, err
	}
	return deploymentOutput(d), st.put("deployment", str(in, "restApiId"), str(in, "deploymentId"), d)
}

func deleteDeployment(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	id := str(in, "deploymentId")
	if _, err := s.loadDeployment(st, apiID, id); err != nil {
		return nil, err
	}
	stages, err := st.list("stage", apiID)
	if err != nil {
		return nil, err
	}
	for _, stage := range stages {
		if str(stage, "deploymentId") == id {
			return nil, badRequest("Active stages pointing to this deployment must be moved or deleted")
		}
	}
	s.compile.Delete(s.compileKey(c.Account, c.Region, apiID, id))
	return nil, st.del("deployment", apiID, id)
}

// ---- stages ----

var stageNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

func checkStageName(name string) error {
	if !stageNamePattern.MatchString(name) {
		return badRequest("Stage name %q can only contain letters, digits and underscores.", name)
	}
	return nil
}

func newStage(now time.Time, name, deployment string, in doc) doc {
	stage := doc{"stageName": name, "deploymentId": deployment, "createdDate": epoch(now), "lastUpdatedDate": epoch(now),
		"cacheClusterEnabled": false, "cacheClusterStatus": "NOT_AVAILABLE", "methodSettings": doc{}, "tracingEnabled": false}
	for _, k := range []string{"description", "variables", "documentationVersion", "canarySettings", "tags", "accessLogSettings", "clientCertificateId", "webAclArn"} {
		if v, ok := in[k]; ok && v != nil {
			stage[k] = v
		}
	}
	if boolean(in, "tracingEnabled") {
		stage["tracingEnabled"] = true
	}
	if boolean(in, "cacheClusterEnabled") {
		stage["cacheClusterEnabled"] = true
		stage["cacheClusterStatus"] = "AVAILABLE"
		size := str(in, "cacheClusterSize")
		if size == "" {
			size = "0.5"
		}
		stage["cacheClusterSize"] = size
	}
	return stage
}

package apigateway

import (
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) loadStage(c protocol.Caller, st store, apiID, name string) (doc, error) {
	stage, err := st.get("stage", apiID, name)
	if err == errMissing {
		return nil, notFound("Invalid stage identifier specified")
	}
	return stage, err
}

func createStage(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	name := str(in, "stageName")
	if err := checkStageName(name); err != nil {
		return nil, err
	}
	if _, err := s.loadDeployment(st, apiID, str(in, "deploymentId")); err != nil {
		return nil, err
	}
	if _, err := st.get("stage", apiID, name); err == nil {
		return nil, conflict("Stage already exists")
	} else if err != errMissing {
		return nil, err
	}
	stage := newStage(s.now(), name, str(in, "deploymentId"), in)
	if canary := obj(stage, "canarySettings"); canary != nil {
		id := str(canary, "deploymentId")
		if id == "" {
			id = str(in, "deploymentId")
		}
		if _, err := s.loadDeployment(st, apiID, id); err != nil {
			return nil, err
		}
		settings, err := canarySettings(canary, id)
		if err != nil {
			return nil, err
		}
		stage["canarySettings"] = settings
	}
	return public(stage), st.put("stage", apiID, name, stage)
}

func getStage(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	stage, err := s.loadStage(c, st, apiID, str(in, "stageName"))
	if err != nil {
		return nil, err
	}
	return public(stage), nil
}

func getStages(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	all, err := st.list("stage", apiID)
	if err != nil {
		return nil, err
	}
	items := []doc{}
	for _, stage := range all {
		if want := str(in, "deploymentId"); want == "" || str(stage, "deploymentId") == want {
			items = append(items, public(stage))
		}
	}
	// GetStages answers {"item": [...]} with no paging.
	return doc{"item": toAny(items)}, nil
}

var stagePatch = patchSpec{
	Fields: map[string]bool{"deploymentId": true, "description": true, "cacheClusterEnabled": true, "cacheClusterSize": true,
		"variables": true, "documentationVersion": true, "accessLogSettings": true, "canarySettings": true,
		"tracingEnabled": true, "clientCertificateId": true, "webAclArn": true},
	Types: map[string]string{"cacheClusterEnabled": "bool", "tracingEnabled": "bool", "percentTraffic": "float", "useStageCache": "bool"},
}

// methodSettingFields maps the patch path of a method setting ("metrics/enabled")
// to the member it sets and its type.
var methodSettingFields = map[string][2]string{
	"metrics/enabled":                                {"metricsEnabled", "bool"},
	"logging/loglevel":                               {"loggingLevel", ""},
	"logging/dataTrace":                              {"dataTraceEnabled", "bool"},
	"throttling/burstLimit":                          {"throttlingBurstLimit", "int"},
	"throttling/rateLimit":                           {"throttlingRateLimit", "float"},
	"caching/enabled":                                {"cachingEnabled", "bool"},
	"caching/ttlInSeconds":                           {"cacheTtlInSeconds", "int"},
	"caching/dataEncrypted":                          {"cacheDataEncrypted", "bool"},
	"caching/requireAuthorizationForCacheControl":    {"requireAuthorizationForCacheControl", "bool"},
	"caching/unauthorizedCacheControlHeaderStrategy": {"unauthorizedCacheControlHeaderStrategy", ""},
}

func defaultMethodSetting() doc {
	return doc{"metricsEnabled": false, "loggingLevel": "OFF", "dataTraceEnabled": false, "throttlingBurstLimit": float64(-1),
		"throttlingRateLimit": float64(-1), "cachingEnabled": false, "cacheTtlInSeconds": float64(300), "cacheDataEncrypted": false,
		"requireAuthorizationForCacheControl": true, "unauthorizedCacheControlHeaderStrategy": "SUCCEED_WITH_RESPONSE_HEADER"}
}

// applyMethodSetting applies a patch to one entry of a stage's methodSettings.
// The path is "/{resource path}/{method}/{group}/{setting}", where the first
// two parts are one escaped segment and */* is every method.
func applyMethodSetting(settings doc, op patchOp) error {
	parts, err := splitPatchPath(op.Path)
	if err != nil {
		return err
	}
	invalid := badRequest("Invalid patch path '%s' specified for op '%s'. Please choose supported operations", op.Path, op.Op)
	if len(parts) < 3 {
		if op.Op == "remove" { // "/*/*" drops every setting of a method
			delete(settings, strings.TrimPrefix(strings.Join(parts, "/"), "/"))
			return nil
		}
		return invalid
	}
	field, ok := methodSettingFields[strings.Join(parts[len(parts)-2:], "/")]
	if !ok {
		return invalid
	}
	key := strings.TrimPrefix(strings.Join(parts[:len(parts)-2], "/"), "/")
	entry := obj(settings, key)
	if entry == nil {
		if op.Op == "remove" {
			return nil
		}
		entry = defaultMethodSetting()
		settings[key] = entry
	}
	switch op.Op {
	case "remove":
		entry[field[0]] = defaultMethodSetting()[field[0]]
	case "add", "replace":
		if op.Value == nil {
			return badRequest("Invalid patch value: the %s operation on '%s' needs a value.", op.Op, op.Path)
		}
		entry[field[0]] = coerce(*op.Value, field[1])
	default:
		return badRequest("Invalid patch operation specified. Must be one of: [add, remove, replace]")
	}
	return nil
}

func updateStage(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	stage, err := s.loadStage(c, st, apiID, str(in, "stageName"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		parts, err := splitPatchPath(op.Path)
		if err != nil {
			return nil, err
		}
		if stagePatch.Fields[parts[0]] {
			if err := applyOne(stage, op, stagePatch); err != nil {
				return nil, err
			}
			continue
		}
		if err := applyMethodSetting(ensure(stage, "methodSettings"), op); err != nil {
			return nil, err
		}
	}
	if id := str(stage, "deploymentId"); id != "" {
		if _, err := s.loadDeployment(st, apiID, id); err != nil {
			return nil, err
		}
	}
	if boolean(stage, "cacheClusterEnabled") {
		stage["cacheClusterStatus"] = "AVAILABLE"
		if str(stage, "cacheClusterSize") == "" {
			stage["cacheClusterSize"] = "0.5"
		}
	} else {
		stage["cacheClusterStatus"] = "NOT_AVAILABLE"
		delete(stage, "cacheClusterSize")
		s.cache.flush(stageCachePrefix(c.Account, c.Region, apiID, str(in, "stageName")))
	}
	if canary := obj(stage, "canarySettings"); canary != nil {
		if p := num(canary, "percentTraffic"); p < 0 || p > 100 {
			return nil, badRequest("Invalid canary percentTraffic %v: use a number from 0 to 100.", p)
		}
		if _, err := s.loadDeployment(st, apiID, str(canary, "deploymentId")); err != nil {
			return nil, err
		}
	}
	stage["lastUpdatedDate"] = epoch(s.now())
	return public(stage), st.put("stage", apiID, str(in, "stageName"), stage)
}

func deleteStage(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	if _, err := s.loadStage(c, st, apiID, str(in, "stageName")); err != nil {
		return nil, err
	}
	s.cache.flush(stageCachePrefix(c.Account, c.Region, apiID, str(in, "stageName")))
	return nil, st.del("stage", apiID, str(in, "stageName"))
}

// flushStageCache drops the stage's cached responses.
func flushStageCache(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	if _, err := s.loadStage(c, st, apiID, str(in, "stageName")); err != nil {
		return nil, err
	}
	s.cache.flush(stageCachePrefix(c.Account, c.Region, apiID, str(in, "stageName")))
	return nil, nil
}

func flushStageAuthorizersCache(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	if _, err := s.loadStage(c, st, apiID, str(in, "stageName")); err != nil {
		return nil, err
	}
	s.auth.forgetAPI(apiID)
	return nil, nil
}

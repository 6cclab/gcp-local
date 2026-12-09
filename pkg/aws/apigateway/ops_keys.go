package apigateway

import (
	"net/url"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func init() {
	for name, f := range map[string]opFunc{
		"CreateApiKey": createApiKey, "GetApiKey": getApiKey, "GetApiKeys": getApiKeys, "UpdateApiKey": updateApiKey, "DeleteApiKey": deleteApiKey,
		"CreateUsagePlan": createUsagePlan, "GetUsagePlan": getUsagePlan, "GetUsagePlans": getUsagePlans,
		"UpdateUsagePlan": updateUsagePlan, "DeleteUsagePlan": deleteUsagePlan,
		"CreateUsagePlanKey": createUsagePlanKey, "GetUsagePlanKey": getUsagePlanKey, "GetUsagePlanKeys": getUsagePlanKeys,
		"DeleteUsagePlanKey": deleteUsagePlanKey,
		"CreateDomainName":   createDomainName, "GetDomainName": getDomainName, "GetDomainNames": getDomainNames,
		"UpdateDomainName": updateDomainName, "DeleteDomainName": deleteDomainName,
		"CreateBasePathMapping": createBasePathMapping, "GetBasePathMapping": getBasePathMapping,
		"GetBasePathMappings": getBasePathMappings, "UpdateBasePathMapping": updateBasePathMapping,
		"DeleteBasePathMapping": deleteBasePathMapping,
		"GetAccount":            getAccount, "UpdateAccount": updateAccount,
		"TagResource": tagResource, "UntagResource": untagResource, "GetTags": getTags,
	} {
		ops[name] = f
	}
}

// ---- API keys ----

func apiKeyOutput(k doc, withValue bool) doc {
	out := public(k)
	if !withValue {
		delete(out, "value")
	}
	return out
}

func (s *Service) loadKey(st store, id string) (doc, error) {
	k, err := st.get("apikey", "", id)
	if err == errMissing {
		return nil, notFound("Invalid API Key identifier specified")
	}
	return k, err
}

func createApiKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	value := str(in, "value")
	if value == "" {
		if value, err = randomString(s.opts.Random, keyAlphabet, 40); err != nil {
			return nil, err
		}
	} else if len(value) < 20 || len(value) > 128 {
		return nil, badRequest("API Key value must be between 20 and 128 characters.")
	}
	all, err := st.list("apikey", "")
	if err != nil {
		return nil, err
	}
	for _, k := range all {
		if str(k, "value") == value {
			return nil, conflict("API Key already exists")
		}
	}
	now := epoch(s.now())
	k := doc{"id": id, "value": value, "name": str(in, "name"), "enabled": boolean(in, "enabled"), "createdDate": now, "lastUpdatedDate": now, "stageKeys": []any{}}
	for _, f := range []string{"description", "customerId", "tags", "stageKeys"} {
		if v, ok := in[f]; ok && v != nil {
			k[f] = v
		}
	}
	return apiKeyOutput(k, true), st.put("apikey", "", id, k)
}

func getApiKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	k, err := s.loadKey(st, str(in, "apiKey"))
	if err != nil {
		return nil, err
	}
	return apiKeyOutput(k, boolean(in, "includeValue")), nil
}

func getApiKeys(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	all, err := st.list("apikey", "")
	if err != nil {
		return nil, err
	}
	var items []doc
	for _, k := range all {
		if q := str(in, "nameQuery"); q != "" && !strings.HasPrefix(str(k, "name"), q) {
			continue
		}
		if cid := str(in, "customerId"); cid != "" && str(k, "customerId") != cid {
			continue
		}
		items = append(items, apiKeyOutput(k, boolean(in, "includeValues")))
	}
	return listOutput(in, items)
}

func updateApiKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	k, err := s.loadKey(st, str(in, "apiKey"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	spec := patchSpec{Fields: map[string]bool{"name": true, "description": true, "enabled": true, "customerId": true, "stageKeys": true},
		Types: map[string]string{"enabled": "bool"}}
	if err := applyPatch(k, ops, spec); err != nil {
		return nil, err
	}
	k["lastUpdatedDate"] = epoch(s.now())
	return apiKeyOutput(k, true), st.put("apikey", "", str(in, "apiKey"), k)
}

func deleteApiKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	id := str(in, "apiKey")
	if _, err := s.loadKey(st, id); err != nil {
		return nil, err
	}
	if _, err := st.db.Exec(`DELETE FROM apigw WHERE region=? AND kind='usageplankey' AND id=?`, st.region, id); err != nil {
		return nil, err
	}
	return nil, st.del("apikey", "", id)
}

// ---- usage plans ----

func (s *Service) loadPlan(st store, id string) (doc, error) {
	p, err := st.get("usageplan", "", id)
	if err == errMissing {
		return nil, notFound("Invalid Usage Plan ID specified. Usage plan with ID %s not found.", id)
	}
	return p, err
}

func checkPlan(p doc) error {
	if q := obj(p, "quota"); q != nil {
		switch str(q, "period") {
		case "DAY", "WEEK", "MONTH":
		default:
			return badRequest("Invalid quota period %q. Valid periods are DAY, WEEK and MONTH.", str(q, "period"))
		}
		if num(q, "limit") < 0 {
			return badRequest("The quota limit can't be negative.")
		}
	}
	return nil
}

func createUsagePlan(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if str(in, "name") == "" {
		return nil, badRequest("Usage plan name is required.")
	}
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	p := doc{"id": id, "name": str(in, "name")}
	for _, f := range []string{"description", "apiStages", "throttle", "quota", "tags"} {
		if v, ok := in[f]; ok && v != nil {
			p[f] = v
		}
	}
	if err := checkPlan(p); err != nil {
		return nil, err
	}
	return public(p), st.put("usageplan", "", id, p)
}

func getUsagePlan(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	p, err := s.loadPlan(st, str(in, "usagePlanId"))
	if err != nil {
		return nil, err
	}
	return public(p), nil
}

func getUsagePlans(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	all, err := st.list("usageplan", "")
	if err != nil {
		return nil, err
	}
	var items []doc
	for _, p := range all {
		if kid := str(in, "keyId"); kid != "" {
			if _, err := st.get("usageplankey", str(p, "id"), kid); err != nil {
				continue
			}
		}
		items = append(items, public(p))
	}
	return listOutput(in, items)
}

func updateUsagePlan(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	p, err := s.loadPlan(st, str(in, "usagePlanId"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	var rest []patchOp
	for _, op := range ops {
		if strings.HasPrefix(op.Path, "/apiStages/") {
			parts, err := splitPatchPath(op.Path)
			if err != nil {
				return nil, err
			}
			if len(parts) < 3 || parts[2] != "throttle" {
				return nil, badRequest("Invalid API stage throttle path %q.", op.Path)
			}
			stages, _ := p["apiStages"].([]any)
			for _, item := range stages {
				stage := item.(map[string]any)
				if str(stage, "apiId")+":"+str(stage, "stage") == parts[1] {
					_, path, _ := strings.Cut(strings.TrimPrefix(op.Path, "/apiStages/"), "/")
					op.Path = "/" + path
					if err := applyOne(stage, op, patchSpec{Types: map[string]string{"burstLimit": "int", "rateLimit": "float"}}); err != nil {
						return nil, err
					}
					break
				}
			}
			continue
		}
		if op.Path == "/apiStages" && op.Value != nil {
			apiID, stage, ok := strings.Cut(*op.Value, ":")
			if !ok {
				return nil, badRequest("Invalid API stage %q: use apiId:stage.", *op.Value)
			}
			stages, _ := p["apiStages"].([]any)
			kept := []any{}
			for _, x := range stages {
				x := x.(map[string]any)
				if str(x, "apiId") != apiID || str(x, "stage") != stage {
					kept = append(kept, x)
				}
			}
			if op.Op != "remove" {
				kept = append(kept, doc{"apiId": apiID, "stage": stage})
			}
			p["apiStages"] = kept
			continue
		}
		rest = append(rest, op)
	}
	spec := patchSpec{Fields: map[string]bool{"name": true, "description": true, "productCode": true, "throttle": true, "quota": true, "apiStages": true},
		Types: map[string]string{"limit": "int", "offset": "int", "burstLimit": "int", "rateLimit": "float"}}
	if err := applyPatch(p, rest, spec); err != nil {
		return nil, err
	}
	if err := checkPlan(p); err != nil {
		return nil, err
	}
	s.usage.forget(str(p, "id"))
	return public(p), st.put("usageplan", "", str(p, "id"), p)
}

func deleteUsagePlan(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	id := str(in, "usagePlanId")
	if _, err := s.loadPlan(st, id); err != nil {
		return nil, err
	}
	s.usage.forget(id)
	if err := st.deleteOwner(id); err != nil {
		return nil, err
	}
	return nil, st.del("usageplan", "", id)
}

func createUsagePlanKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	planID := str(in, "usagePlanId")
	if _, err := s.loadPlan(st, planID); err != nil {
		return nil, err
	}
	if str(in, "keyType") != "API_KEY" {
		return nil, badRequest("Invalid key type %q. The only key type is API_KEY.", str(in, "keyType"))
	}
	k, err := s.loadKey(st, str(in, "keyId"))
	if err != nil {
		return nil, err
	}
	if _, err := st.get("usageplankey", planID, str(k, "id")); err == nil {
		return nil, conflict("Usage plan key already exists for this usage plan")
	}
	out := doc{"id": str(k, "id"), "type": "API_KEY", "name": str(k, "name"), "value": str(k, "value")}
	return out, st.put("usageplankey", planID, str(k, "id"), out)
}

func getUsagePlanKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := s.loadPlan(st, str(in, "usagePlanId")); err != nil {
		return nil, err
	}
	k, err := st.get("usageplankey", str(in, "usagePlanId"), str(in, "keyId"))
	if err == errMissing {
		return nil, notFound("Invalid API Key identifier specified")
	}
	return k, err
}

func getUsagePlanKeys(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	planID := str(in, "usagePlanId")
	if _, err := s.loadPlan(st, planID); err != nil {
		return nil, err
	}
	all, err := st.list("usageplankey", planID)
	if err != nil {
		return nil, err
	}
	var items []doc
	for _, k := range all {
		if q := str(in, "nameQuery"); q == "" || strings.HasPrefix(str(k, "name"), q) {
			items = append(items, k)
		}
	}
	return listOutput(in, items)
}

func deleteUsagePlanKey(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := getUsagePlanKey(s, c, st, in); err != nil {
		return nil, err
	}
	return nil, st.del("usageplankey", str(in, "usagePlanId"), str(in, "keyId"))
}

// ---- domain names and base path mappings: stored, not served ----

func domainOutput(c protocol.Caller, d doc) doc {
	out := public(d)
	return out
}

func createDomainName(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	name := strings.ToLower(str(in, "domainName"))
	if name == "" {
		return nil, badRequest("Domain name is required.")
	}
	if _, err := st.get("domain", "", name); err == nil {
		return nil, conflict("Domain name already exists")
	}
	d := doc{"domainName": name, "domainNameStatus": "AVAILABLE", "securityPolicy": "TLS_1_2"}
	for _, f := range []string{"certificateName", "certificateArn", "regionalCertificateName", "regionalCertificateArn", "securityPolicy",
		"endpointConfiguration", "tags", "mutualTlsAuthentication", "ownershipVerificationCertificateArn"} {
		if v, ok := in[f]; ok && v != nil {
			d[f] = v
		}
	}
	regional := false
	for _, t := range strList(obj(d, "endpointConfiguration"), "types") {
		regional = regional || t == "REGIONAL"
	}
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	if regional {
		d["regionalDomainName"] = "d-" + id + ".execute-api." + c.Region + ".amazonaws.com"
		d["regionalHostedZoneId"] = "Z1UJRXOUMOOFQ8"
	} else {
		d["distributionDomainName"] = id + ".cloudfront.net"
		d["distributionHostedZoneId"] = "Z2FDTNDATAQYW2"
		d["endpointConfiguration"] = doc{"types": []any{"EDGE"}}
	}
	if err := st.put("domain", "", name, d); err != nil {
		return nil, err
	}
	s.domains.invalidate()
	return domainOutput(c, d), nil
}

func (s *Service) loadDomain(st store, name string) (doc, error) {
	d, err := st.get("domain", "", strings.ToLower(name))
	if err == errMissing {
		return nil, notFound("Invalid domain name identifier specified")
	}
	return d, err
}

func getDomainName(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadDomain(st, str(in, "domainName"))
	if err != nil {
		return nil, err
	}
	return domainOutput(c, d), nil
}

func getDomainNames(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	all, err := st.list("domain", "")
	if err != nil {
		return nil, err
	}
	items := make([]doc, len(all))
	for i, d := range all {
		items[i] = domainOutput(c, d)
	}
	return listOutput(in, items)
}

func updateDomainName(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadDomain(st, str(in, "domainName"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	spec := patchSpec{Fields: map[string]bool{"certificateName": true, "certificateArn": true, "regionalCertificateName": true,
		"regionalCertificateArn": true, "securityPolicy": true, "endpointConfiguration": true, "mutualTlsAuthentication": true}}
	if err := applyPatch(d, ops, spec); err != nil {
		return nil, err
	}
	return domainOutput(c, d), st.put("domain", "", str(d, "domainName"), d)
}

func deleteDomainName(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadDomain(st, str(in, "domainName"))
	if err != nil {
		return nil, err
	}
	if err := st.deleteOwner(str(d, "domainName")); err != nil {
		return nil, err
	}
	defer s.domains.invalidate()
	return nil, st.del("domain", "", str(d, "domainName"))
}

func mappingKey(path string) string {
	if path == "" || path == "(none)" {
		return "(none)"
	}
	return path
}

func createBasePathMapping(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadDomain(st, str(in, "domainName"))
	if err != nil {
		return nil, err
	}
	if _, err := s.loadAPI(c, st, str(in, "restApiId")); err != nil {
		return nil, err
	}
	key := mappingKey(str(in, "basePath"))
	if _, err := st.get("basepath", str(d, "domainName"), key); err == nil {
		return nil, conflict("Base path already exists for this domain name")
	}
	m := doc{"basePath": key, "restApiId": str(in, "restApiId")}
	if v := str(in, "stage"); v != "" {
		m["stage"] = v
	}
	return m, st.put("basepath", str(d, "domainName"), key, m)
}

func (s *Service) loadMapping(st store, in doc) (doc, doc, error) {
	d, err := s.loadDomain(st, str(in, "domainName"))
	if err != nil {
		return nil, nil, err
	}
	m, err := st.get("basepath", str(d, "domainName"), mappingKey(str(in, "basePath")))
	if err == errMissing {
		return nil, nil, notFound("Invalid base path mapping identifier specified")
	}
	return d, m, err
}

func getBasePathMapping(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	_, m, err := s.loadMapping(st, in)
	return m, err
}

func getBasePathMappings(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadDomain(st, str(in, "domainName"))
	if err != nil {
		return nil, err
	}
	items, err := st.list("basepath", str(d, "domainName"))
	if err != nil {
		return nil, err
	}
	return listOutput(in, items)
}

func updateBasePathMapping(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, m, err := s.loadMapping(st, in)
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(m, ops, patchSpec{Fields: map[string]bool{"basePath": true, "restApiId": true, "stage": true}}); err != nil {
		return nil, err
	}
	if err := st.del("basepath", str(d, "domainName"), mappingKey(str(in, "basePath"))); err != nil {
		return nil, err
	}
	m["basePath"] = mappingKey(str(m, "basePath"))
	return m, st.put("basepath", str(d, "domainName"), str(m, "basePath"), m)
}

func deleteBasePathMapping(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, _, err := s.loadMapping(st, in)
	if err != nil {
		return nil, err
	}
	return nil, st.del("basepath", str(d, "domainName"), mappingKey(str(in, "basePath")))
}

// ---- account ----

func loadAccount(st store) (doc, error) {
	a, err := st.get("account", "", "account")
	if err == errMissing {
		return doc{"throttleSettings": doc{"burstLimit": float64(5000), "rateLimit": float64(10000)},
			"features": []any{"UsagePlans"}, "apiKeyVersion": "4"}, nil
	}
	return a, err
}

func getAccount(s *Service, c protocol.Caller, st store, in doc) (doc, error) { return loadAccount(st) }

func updateAccount(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	a, err := loadAccount(st)
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(a, ops, patchSpec{Fields: map[string]bool{"cloudwatchRoleArn": true, "features": true}}); err != nil {
		return nil, err
	}
	return a, st.put("account", "", "account", a)
}

// ---- tags ----

// taggable finds the document a tag ARN names, and saves it.
func (s *Service) taggable(c protocol.Caller, st store, arn string) (d doc, save func() error, err error) {
	path, found := strings.CutPrefix(arn, "arn:aws:apigateway:"+c.Region+"::")
	if !found {
		return nil, nil, badRequest("Invalid ARN specified in the request: %s", arn)
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	lookup := func(kind, owner, id string, notFoundMsg string) (doc, func() error, error) {
		d, err := st.get(kind, owner, id)
		if err == errMissing {
			return nil, nil, notFound("%s", notFoundMsg)
		}
		return d, func() error { return st.put(kind, owner, id, d) }, err
	}
	switch {
	case len(parts) == 2 && parts[0] == "restapis":
		return lookup("restapi", "", parts[1], "Invalid REST API identifier specified "+c.Account+":"+parts[1])
	case len(parts) == 4 && parts[0] == "restapis" && parts[2] == "stages":
		return lookup("stage", parts[1], parts[3], "Invalid stage identifier specified")
	case len(parts) == 2 && parts[0] == "apikeys":
		return lookup("apikey", "", parts[1], "Invalid API Key identifier specified")
	case len(parts) == 2 && parts[0] == "usageplans":
		return lookup("usageplan", "", parts[1], "Invalid Usage Plan ID specified")
	case len(parts) == 2 && parts[0] == "domainnames":
		return lookup("domain", "", strings.ToLower(parts[1]), "Invalid domain name identifier specified")
	}
	return nil, nil, badRequest("Invalid ARN specified in the request: %s", arn)
}

func tagResource(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	arn, _ := url.PathUnescape(str(in, "resourceArn"))
	d, save, err := s.taggable(c, st, arn)
	if err != nil {
		return nil, err
	}
	tags := ensure(d, "tags")
	for k, v := range obj(in, "tags") {
		tags[k] = v
	}
	return nil, save()
}

func untagResource(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	arn, _ := url.PathUnescape(str(in, "resourceArn"))
	d, save, err := s.taggable(c, st, arn)
	if err != nil {
		return nil, err
	}
	tags := ensure(d, "tags")
	for _, k := range strList(in, "tagKeys") {
		delete(tags, k)
	}
	return nil, save()
}

func getTags(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	arn, _ := url.PathUnescape(str(in, "resourceArn"))
	d, _, err := s.taggable(c, st, arn)
	if err != nil {
		return nil, err
	}
	return doc{"tags": ensure(d, "tags")}, nil
}

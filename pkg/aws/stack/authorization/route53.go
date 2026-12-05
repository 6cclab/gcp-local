package authorization

import "strings"

// Route 53's resource ARNs omit both region and account.
// https://docs.aws.amazon.com/service-authorization/latest/reference/list_route53.html
func route53Reference() map[string]specification {
	out := map[string]specification{}
	add := func(operations string, types ...string) {
		resources := map[string][]string{}
		for _, resource := range types {
			resources[resource] = []string{"arn:${Partition}:route53:::" + resource + "/${" + route53IDField[resource] + "}"}
		}
		for _, operation := range strings.Fields(operations) {
			out[operation] = specification{Resources: resources}
		}
	}
	add(`CreateHostedZone CreateReusableDelegationSet CreateHealthCheck CreateTrafficPolicy
		GetHealthCheckCount GetHostedZoneCount GetTrafficPolicyInstanceCount ListHealthChecks ListHostedZones
		ListHostedZonesByName ListReusableDelegationSets ListTrafficPolicies ListTrafficPolicyInstances`)
	add(`ActivateKeySigningKey AssociateVPCWithHostedZone ChangeResourceRecordSets CreateKeySigningKey
		CreateQueryLoggingConfig DeactivateKeySigningKey DeleteHostedZone DeleteKeySigningKey
		DisableHostedZoneDNSSEC DisassociateVPCFromHostedZone EnableHostedZoneDNSSEC GetDNSSEC GetHostedZone
		ListQueryLoggingConfigs ListResourceRecordSets ListTrafficPolicyInstancesByHostedZone UpdateHostedZoneComment`, "hostedzone")
	add("GetChange", "change")
	add("GetReusableDelegationSet DeleteReusableDelegationSet", "delegationset")
	add("DeleteHealthCheck GetHealthCheck GetHealthCheckLastFailureReason GetHealthCheckStatus UpdateHealthCheck", "healthcheck")
	add("GetQueryLoggingConfig DeleteQueryLoggingConfig", "queryloggingconfig")
	add("CreateTrafficPolicyVersion DeleteTrafficPolicy GetTrafficPolicy ListTrafficPolicyInstancesByPolicy ListTrafficPolicyVersions UpdateTrafficPolicyComment", "trafficpolicy")
	add("DeleteTrafficPolicyInstance GetTrafficPolicyInstance UpdateTrafficPolicyInstance", "trafficpolicyinstance")
	add("CreateTrafficPolicyInstance", "hostedzone", "trafficpolicy")
	add("ChangeTagsForResource ListTagsForResource ListTagsForResources", "healthcheck", "hostedzone")
	return out
}

var route53IDField = map[string]string{
	"change": "Id", "delegationset": "Id", "queryloggingconfig": "Id", "trafficpolicyinstance": "Id",
	"hostedzone": "HostedZoneId", "healthcheck": "HealthCheckId", "trafficpolicy": "TrafficPolicyId",
}

func route53ResourceFields(fields map[string]any, operation string) {
	strip := func(key string) {
		var ids []string
		for _, id := range stringsFrom(fields[key]) {
			ids = append(ids, id[strings.LastIndex(id, "/")+1:])
		}
		fields[key] = ids
	}
	switch operation {
	case "ChangeTagsForResource", "ListTagsForResource", "ListTagsForResources":
		typ, _ := fields["ResourceType"].(string)
		if key := route53IDField[typ]; key != "" {
			fields[key] = fields["ResourceId"]
			if operation == "ListTagsForResources" {
				fields[key] = fields["ResourceIds"]
			}
		}
	case "GetHostedZone", "DeleteHostedZone", "UpdateHostedZoneComment":
		fields["HostedZoneId"] = fields["Id"]
	case "ListResourceRecordSets":
		if len(stringsFrom(fields["HostedZoneId"])) == 0 {
			fields["HostedZoneId"] = fields["Id"]
		}
	case "GetTrafficPolicy", "CreateTrafficPolicyVersion", "ListTrafficPolicyVersions", "DeleteTrafficPolicy", "UpdateTrafficPolicyComment":
		fields["TrafficPolicyId"] = fields["Id"]
	}
	for _, key := range []string{"Id", "HostedZoneId", "HealthCheckId", "TrafficPolicyId"} {
		strip(key)
	}
}

func route53Conditions(action string, fields map[string]any, context map[string][]string) {
	switch action {
	case "route53:ChangeResourceRecordSets":
		batch, _ := fields["ChangeBatch"].(map[string]any)
		changes, _ := batch["Changes"].([]any)
		for _, item := range changes {
			change, _ := item.(map[string]any)
			record, _ := change["ResourceRecordSet"].(map[string]any)
			if action, ok := change["Action"].(string); ok {
				context["route53:ChangeResourceRecordSetsActions"] = append(context["route53:ChangeResourceRecordSetsActions"], action)
			}
			if name, ok := record["Name"].(string); ok {
				context["route53:ChangeResourceRecordSetsNormalizedRecordNames"] = append(context["route53:ChangeResourceRecordSetsNormalizedRecordNames"], strings.TrimSuffix(strings.ToLower(name), "."))
			}
			if typ, ok := record["Type"].(string); ok {
				context["route53:ChangeResourceRecordSetsRecordTypes"] = append(context["route53:ChangeResourceRecordSetsRecordTypes"], typ)
			}
		}
	case "route53:CreateHostedZone", "route53:AssociateVPCWithHostedZone", "route53:DisassociateVPCFromHostedZone":
		vpc, _ := fields["VPC"].(map[string]any)
		region, _ := vpc["VPCRegion"].(string)
		id, _ := vpc["VPCId"].(string)
		if region != "" && id != "" {
			context["route53:VPCs"] = []string{"VPCId=" + id + ",VPCRegion=" + region}
		}
	}
}

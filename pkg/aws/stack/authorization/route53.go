package authorization

import "strings"

// route53ResourceFields puts the request's resource ID where the service
// reference's Route 53 ARNs expect it (arn:aws:route53:::TYPE/${Id}), without
// the "/hostedzone/" style prefix the API accepts.
func route53ResourceFields(fields map[string]any, operation string) {
	var ids []string
	switch operation {
	case "ListTagsForResources":
		ids = stringsFrom(fields["ResourceIds"])
	case "ChangeTagsForResource", "ListTagsForResource":
		ids = stringsFrom(fields["ResourceId"])
	default:
		for _, key := range []string{"Id", "HostedZoneId", "HealthCheckId", "TrafficPolicyId"} {
			if ids = stringsFrom(fields[key]); len(ids) > 0 {
				break
			}
		}
	}
	for i, id := range ids {
		ids[i] = id[strings.LastIndex(id, "/")+1:]
	}
	if len(ids) > 0 {
		fields["Id"] = ids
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

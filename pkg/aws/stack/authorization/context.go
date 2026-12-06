package authorization

import (
	"encoding/json"
	"strconv"
	"strings"
)

var conditionFields = map[string]string{
	"acm:ValidationMethod":                  "ValidationMethod",
	"acm:KeyAlgorithm":                      "KeyAlgorithm",
	"cloudwatch:namespace":                  "Namespace",
	"iam:PolicyARN":                         "PolicyArn",
	"iam:PermissionsBoundary":               "PermissionsBoundary",
	"kms:KeySpec":                           "KeySpec",
	"kms:KeyUsage":                          "KeyUsage",
	"kms:KeyOrigin":                         "Origin",
	"kms:EncryptionAlgorithm":               "EncryptionAlgorithm",
	"kms:SigningAlgorithm":                  "SigningAlgorithm",
	"kms:MessageType":                       "MessageType",
	"kms:MacAlgorithm":                      "MacAlgorithm",
	"elasticloadbalancing:ListenerProtocol": "Protocol",
	"elasticloadbalancing:SecurityPolicy":   "SslPolicy",
	"elasticloadbalancing:Scheme":           "Scheme",
	"elasticloadbalancing:SecurityGroup":    "SecurityGroups",
	"elasticloadbalancing:Subnet":           "Subnets",
	"ssm:Overwrite":                         "Overwrite",
	"ssm:Recursive":                         "Recursive",
	"ssm:WithDecryption":                    "WithDecryption",
	"autoscaling:MinSize":                   "MinSize",
	"autoscaling:MaxSize":                   "MaxSize",
	"autoscaling:LaunchConfigurationName":   "LaunchConfigurationName",
	"autoscaling:LoadBalancerNames":         "LoadBalancerNames",
	"autoscaling:TargetGroupARNs":           "TargetGroupARNs",
	"organizations:PolicyType":              "PolicyType",
	"account:AlternateContactTypes":         "AlternateContactType",
}

// ConditionInputs supplies modeled request parameters for condition keys
// listed in the service authorization reference.
func ConditionInputs(action string, fields map[string]any, context map[string][]string) {
	if action == "acm:RequestCertificate" {
		context["acm:DomainNames"] = append(stringsFrom(fields["DomainName"]), stringsFrom(fields["SubjectAlternativeNames"])...)
		method, _ := fields["ValidationMethod"].(string)
		if method == "" {
			method = "EMAIL"
		}
		context["acm:ValidationMethod"] = []string{method}
		algorithm, _ := fields["KeyAlgorithm"].(string)
		if algorithm == "" {
			algorithm = "RSA-2048"
		}
		context["acm:KeyAlgorithm"] = []string{algorithm}
	}
	if strings.HasPrefix(action, "route53:") {
		route53Conditions(action, fields, context)
	}
	if strings.HasPrefix(action, "autoscaling:") {
		if zones, ok := fields["VPCZoneIdentifier"].(string); ok {
			context["autoscaling:VPCZoneIdentifiers"] = strings.Split(zones, ",")
		}
		template, _ := fields["LaunchTemplate"].(map[string]any)
		if mixed, ok := fields["MixedInstancesPolicy"].(map[string]any); ok {
			if launch, ok := mixed["LaunchTemplate"].(map[string]any); ok {
				template, _ = launch["LaunchTemplateSpecification"].(map[string]any)
			}
		}
		if template != nil {
			version, _ := template["Version"].(string)
			number, err := strconv.Atoi(version)
			context["autoscaling:LaunchTemplateVersionSpecified"] = []string{strconv.FormatBool(err == nil && number > 0)}
		}
	}
	for _, key := range Conditions(action) {
		field, ok := conditionFields[key]
		if !ok {
			continue
		}
		switch v := fields[field].(type) {
		case bool:
			context[key] = []string{strconv.FormatBool(v)}
		case float64:
			context[key] = []string{strconv.FormatFloat(v, 'f', -1, 64)}
		case json.Number:
			context[key] = []string{v.String()}
		default:
			if values := stringsFrom(v); len(values) > 0 {
				context[key] = values
			}
		}
	}
}

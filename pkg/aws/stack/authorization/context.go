package authorization

import (
	"encoding/json"
	"strconv"
	"strings"
)

var conditionFields = map[string]string{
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
}

// ConditionInputs supplies modeled request parameters for condition keys
// listed in the service authorization reference.
func ConditionInputs(action string, fields map[string]any, context map[string][]string) {
	if strings.HasPrefix(action, "route53:") {
		route53Conditions(action, fields, context)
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

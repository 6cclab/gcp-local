package authorization

// PassedRoles returns execution roles supplied by an operation.
func PassedRoles(service, operation string, fields map[string]any) (string, []string) {
	var values []string
	switch service {
	case "autoscaling":
		switch operation {
		case "CreateAutoScalingGroup", "UpdateAutoScalingGroup":
			values = append(stringsFrom(fields["ServiceLinkedRoleARN"]), nestedRoles(fields["LifecycleHookSpecificationList"])...)
		case "PutLifecycleHook":
			values = stringsFrom(fields["RoleARN"])
		}
	case "cloudformation":
		switch operation {
		case "CreateStack", "UpdateStack", "CreateChangeSet", "DeleteStack", "ContinueUpdateRollback":
			values = stringsFrom(fields["RoleARN"])
		}
	case "lambda":
		if operation == "CreateFunction" || operation == "UpdateFunctionConfiguration" {
			values = stringsFrom(fields["Role"])
		}
	case "states":
		if operation == "CreateStateMachine" || operation == "UpdateStateMachine" || operation == "TestState" {
			values = stringsFrom(fields["roleArn"])
		}
	case "events":
		if operation == "PutRule" {
			values = stringsFrom(fields["RoleArn"])
		}
		if operation == "PutTargets" {
			values = nestedRoles(fields)
		}
	case "firehose":
		if operation == "CreateDeliveryStream" || operation == "UpdateDestination" {
			values = nestedRoles(fields)
		}
	case "logs":
		if operation == "PutSubscriptionFilter" {
			values = stringsFrom(fields["roleArn"])
		}
	case "sns":
		if operation == "Subscribe" {
			if attrs, ok := fields["Attributes"].(map[string]any); ok {
				values = stringsFrom(attrs["SubscriptionRoleArn"])
			}
		}
		if operation == "SetSubscriptionAttributes" && fields["AttributeName"] == "SubscriptionRoleArn" {
			values = stringsFrom(fields["AttributeValue"])
		}
	}
	return service + ".amazonaws.com", values
}

func nestedRoles(value any) []string {
	var result []string
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			switch key {
			case "RoleARN", "RoleArn", "roleArn":
				result = append(result, stringsFrom(child)...)
			default:
				result = append(result, nestedRoles(child)...)
			}
		}
	case []any:
		for _, child := range v {
			result = append(result, nestedRoles(child)...)
		}
	}
	return result
}

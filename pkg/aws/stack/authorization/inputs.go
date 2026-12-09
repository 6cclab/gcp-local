package authorization

import (
	"maps"
	"net/url"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func resourceFields(service, operation string, input map[string]any) map[string]any {
	fields := make(map[string]any, len(input))
	maps.Copy(fields, input)
	alias := func(dest string, sources ...string) {
		if _, ok := fields[dest]; ok {
			return
		}
		for _, key := range append([]string{dest}, sources...) {
			if value, ok := fields[key]; ok {
				fields[dest] = value
				return
			}
			for inputKey, value := range fields {
				if strings.EqualFold(key, inputKey) {
					fields[dest] = value
					return
				}
			}
		}
	}
	switch service {
	case "acm":
		alias("ResourceArn", "CertificateArn")
		if operation == "ImportCertificate" || operation == "RequestCertificate" {
			fields["CertificateId"] = "*"
		}
	case "sso":
		alias("AccountId", "TargetId")
		if arn, ok := fields["InstanceArn"].(string); ok {
			fields["InstanceId"] = strings.TrimPrefix(arn, "arn:aws:sso:::instance/")
		}
		if arn, ok := fields["PermissionSetArn"].(string); ok {
			fields["PermissionSetId"] = arn[strings.LastIndex(arn, "/")+1:]
		}
		if operation == "CreatePermissionSet" {
			fields["PermissionSetId"] = "*"
		}
	case "organizations":
		if inputType, ok := fields["PolicyType"].(string); ok && inputType != "" {
			fields["PolicyType"] = strings.ToLower(inputType)
		}
	case "servicediscovery":
		// A request names a namespace or service by ID or ARN; calls that
		// name them some other way (by name, or by an operation's ID) match
		// any.
		switch operation {
		case "GetNamespace", "DeleteNamespace", "UpdateHttpNamespace", "UpdatePrivateDnsNamespace", "UpdatePublicDnsNamespace":
			alias("NamespaceId", "Id")
		case "GetService", "DeleteService", "UpdateService":
			alias("ServiceId", "Id")
		}
		for _, key := range []string{"NamespaceId", "ServiceId"} {
			if fields[key] == nil {
				fields[key] = "*"
			}
		}
	case "scheduler":
		switch operation {
		case "CreateScheduleGroup", "GetScheduleGroup", "DeleteScheduleGroup":
			alias("GroupName", "Name")
		case "ListTagsForResource", "TagResource", "UntagResource":
			alias("GroupName", "ResourceArn")
		default:
			alias("ScheduleName", "Name")
			if fields["GroupName"] == nil || fields["GroupName"] == "" {
				fields["GroupName"] = "default"
			}
		}
	case "route53":
		route53ResourceFields(fields, operation)
	case "ecs":
		// The service reference's placeholders; the API takes names or ARNs.
		alias("ClusterName", "cluster", "clusters")
		alias("ServiceName", "service", "services")
		alias("TaskId", "task", "tasks")
		alias("CapacityProviderName", "name", "capacityProvider", "capacityProviders")
		cluster, _ := fields["ClusterName"].(string)
		if operation != "DescribeClusters" {
			switch {
			case cluster == "":
				fields["ClusterName"] = "default"
			case strings.Contains(cluster, ":cluster/"):
				fields["ClusterName"] = cluster[strings.LastIndex(cluster, "/")+1:]
			}
		}
		var ids []string
		for _, id := range stringsFrom(fields["TaskId"]) {
			ids = append(ids, id[strings.LastIndex(id, "/")+1:])
		}
		if len(ids) > 0 {
			fields["TaskId"] = ids
		}
		// taskDefinition is family, family:revision or an ARN; family alone
		// means the latest active revision, so any revision matches.
		definition, _ := fields["taskDefinition"].(string)
		if definition == "" {
			definition, _ = fields["family"].(string)
		}
		if definition != "" {
			definition = definition[strings.LastIndex(definition, "/")+1:]
			family, revision, found := strings.Cut(definition, ":")
			if !found {
				revision = "*"
			}
			fields["TaskDefinitionFamilyName"], fields["TaskDefinitionRevisionNumber"] = family, revision
		}
	case "eks":
		alias("ClusterName", "name")
		alias("NodegroupName")
		alias("AddonName")
		alias("FargateProfileName")
	case "elasticloadbalancing":
		alias("ResourceArn", "ResourceArns", "LoadBalancerArn", "ListenerArn", "RuleArn", "TargetGroupArn", "TrustStoreArn")
		alias("LoadBalancerName", "Name", "LoadBalancerArn")
		alias("TargetGroupName", "Name", "TargetGroupArn")
		alias("TrustStoreName", "Name", "TrustStoreArn")
		if operation == "SetRulePriorities" {
			if priorities, ok := input["RulePriorities"].([]any); ok {
				var arns []string
				for _, entry := range priorities {
					if pair, ok := entry.(map[string]any); ok {
						arns = append(arns, stringsFrom(pair["RuleArn"])...)
					}
				}
				fields["ResourceArn"] = arns
			}
		}
		switch operation {
		case "CreateLoadBalancer":
			fields["LoadBalancerId"] = "*"
		case "CreateTargetGroup":
			fields["TargetGroupId"] = "*"
		case "CreateTrustStore":
			fields["TrustStoreId"] = "*"
		}
	case "iam":
		alias("UserNameWithPath", "UserName", "PolicySourceArn")
		alias("RoleNameWithPath", "RoleName", "PolicySourceArn")
		alias("GroupNameWithPath", "GroupName", "PolicySourceArn")
		alias("PolicyNameWithPath", "PolicyName", "PolicyArn")
		alias("OidcProviderName", "OpenIDConnectProviderArn", "Url")
		if value, ok := fields["OidcProviderName"].(string); ok {
			fields["OidcProviderName"] = strings.TrimPrefix(value, "https://")
		}
		alias("InstanceProfileNameWithPath", "InstanceProfileName")
		if path, ok := fields["Path"].(string); ok && path != "" {
			for _, key := range []string{"UserNameWithPath", "RoleNameWithPath", "GroupNameWithPath", "PolicyNameWithPath", "InstanceProfileNameWithPath"} {
				if name, ok := fields[key].(string); ok && !strings.HasPrefix(name, "arn:") {
					fields[key] = strings.Trim(path, "/") + "/" + name
					fields[key] = strings.TrimPrefix(fields[key].(string), "/")
				}
			}
		}
	case "s3":
		alias("BucketName", "Bucket")
		alias("ObjectName", "Key")
	case "sqs":
		alias("QueueName", "SourceArn")
		if raw, ok := fields["QueueUrl"].(string); ok {
			if parsed, err := url.Parse(raw); err == nil {
				account, name, ok := strings.Cut(strings.Trim(parsed.Path, "/"), "/")
				if ok && awslocal.ValidAccount(account) && name != "" {
					fields["Account"] = account
					fields["QueueName"] = name
				}
			}
		}
		if owner, ok := fields["QueueOwnerAWSAccountId"].(string); ok && awslocal.ValidAccount(owner) {
			fields["Account"] = owner
		}
	case "sns":
		alias("TopicName", "Name", "TopicArn", "TargetArn", "ResourceArn")
		if sub, ok := fields["SubscriptionArn"].(string); ok {
			if i := strings.LastIndex(sub, ":"); i >= 0 {
				fields["TopicName"] = sub[:i]
			}
		}
	case "ssm":
		alias("ResourceId", "OpsItemId")
		alias("DocumentName", "Name")
		alias("BucketName", "OutputS3BucketName")
		alias("AssociationId", "AssociationIds")
		alias("InstanceId", "InstanceIds", "Target")
		if fields["InstanceId"] == nil {
			if targets, ok := fields["Targets"].([]any); ok {
				var ids []string
				for _, target := range targets {
					t, _ := target.(map[string]any)
					if key, _ := t["Key"].(string); strings.EqualFold(key, "InstanceIds") {
						for _, id := range stringsFrom(t["Values"]) {
							if id != "*" {
								ids = append(ids, id)
							}
						}
					}
				}
				fields["InstanceId"] = ids
			}
		}
		if operation == "StartAutomationExecution" {
			alias("AutomationDefinitionName", "DocumentName")
			alias("VersionId", "DocumentVersion")
			if fields["VersionId"] == nil {
				fields["VersionId"] = "$DEFAULT"
			}
		}
		if kind, ok := fields["ResourceType"].(string); ok {
			switch kind {
			case "Document":
				alias("DocumentName", "ResourceId")
			case "Association":
				alias("AssociationId", "ResourceId")
			case "Parameter":
				alias("ParameterNameWithoutLeadingSlash", "ResourceId")
			}
		}
		alias("ParameterNameWithoutLeadingSlash", "Name", "Names", "Path")
		for _, name := range stringsFrom(fields["ParameterNameWithoutLeadingSlash"]) {
			if operation == "GetParametersByPath" {
				name = strings.TrimSuffix(name, "/") + "/*"
			}
			values, _ := fields["ParameterPaths"].([]string)
			fields["ParameterPaths"] = append(values, strings.TrimPrefix(name, "/"))
		}
		fields["ParameterNameWithoutLeadingSlash"] = fields["ParameterPaths"]
	case "lambda":
		alias("LayerVersion", "VersionNumber")
		alias("LayerName", "Arn")
		alias("FunctionName", "Resource")
		alias("CodeSigningConfigId", "CodeSigningConfigArn")
		if value, ok := fields["VersionNumber"].(float64); ok {
			fields["LayerVersion"] = strconv.FormatInt(int64(value), 10)
		}
		if f, ok := fields["FunctionName"].(string); ok {
			if q, ok := fields["Qualifier"].(string); ok && q != "" {
				fields["FunctionName"] = f + ":" + q
			}
		}
	case "events":
		if arn, ok := fields["EventBusName"].(string); ok {
			if bus, err := awslocal.ParseARN(arn); err == nil && bus.Service == "events" {
				fields["EventBusName"] = strings.TrimPrefix(bus.Resource, "event-bus/")
				fields["Account"], fields["Region"] = bus.Account, bus.Region
			}
		}
		alias("RuleName", "Rule", "Name")
		if operation != "PutRule" && !strings.Contains(operation, "Rule") && !strings.Contains(operation, "Targets") {
			alias("EventBusName", "Name")
		}
		if entries, ok := fields["Entries"].([]any); ok {
			var names []string
			for _, entry := range entries {
				m, _ := entry.(map[string]any)
				name, _ := m["EventBusName"].(string)
				if name == "" {
					name = "default"
				}
				names = append(names, name)
			}
			fields["EventBusName"] = names
		}
	case "autoscaling":
		alias("GroupFriendlyName", "AutoScalingGroupName", "AutoScalingGroupNames")
		alias("LaunchConfigurationName", "LaunchConfigurationNames")
	case "cloudwatch":
		alias("InsightRuleName", "RuleName", "RuleNames")
		alias("MetricStreamName", "Name", "Names")
		alias("AlarmName", "AlarmNames", "ResourceARN")
		alias("DashboardName", "DashboardNames", "ResourceARN")
	case "states":
		alias("StateMachineName", "StateMachineArn", "Name", "ExecutionArn")
		alias("ActivityName", "ActivityArn", "Name")
		alias("ExecutionId", "ExecutionArn")
		alias("MapRunId", "MapRunArn")
	case "logs":
		alias("LogGroupName", "LogGroupIdentifier")
		alias("LogStreamName")
		alias("DestinationName")
	case "kinesis":
		// A request names its stream by name or ARN, and the unused one is
		// an empty string in the decoded input.
		for _, key := range []string{"StreamName", "ConsumerName"} {
			if value, ok := fields[key].(string); ok && value == "" {
				delete(fields, key)
			}
		}
		alias("StreamName", "StreamARN")
		alias("ConsumerName", "ConsumerARN")
		alias("ConsumerCreationTimpstamp", "ConsumerARN")
	case "kms":
		alias("Alias", "AliasName")
		if value, ok := fields["Alias"].(string); ok {
			fields["Alias"] = strings.TrimPrefix(value, "alias/")
		}
		alias("KeyId", "TargetKeyId")
	case "secretsmanager":
		alias("SecretId", "Name")
	case "dynamodb":
		alias("TableName", "TableArn", "ResourceArn", "StreamArn")
		alias("StreamLabel", "StreamArn", "ResourceArn")
		alias("BackupName", "BackupArn")
		alias("ExportName", "ExportArn")
		alias("ImportName", "ImportArn")
		if nested, ok := fields["RequestItems"].(map[string]any); ok {
			var names []string
			for table := range nested {
				names = append(names, table)
			}
			fields["TableName"] = names
		}
		if entries, ok := fields["TransactItems"].([]any); ok {
			var names []string
			for _, entry := range entries {
				m, _ := entry.(map[string]any)
				for _, value := range m {
					item, _ := value.(map[string]any)
					names = append(names, stringsFrom(item["TableName"])...)
				}
			}
			fields["TableName"] = names
		}
	case "ses":
		alias("IdentityName", "Identity", "Source", "EmailAddress", "Domain", "Identities")
		alias("ConfigurationSetName", "ConfigurationSet")
	case "ec2":
		// The service reference names resources by singular IDs; EC2 requests
		// often take lists (InstanceId.N becomes InstanceIds).
		alias("InstanceId", "InstanceIds")
		alias("SecurityGroupId", "GroupId", "SecurityGroupIds", "GroupIds")
		alias("NetworkInterfaceId", "NetworkInterfaceIds")
		alias("VolumeId", "VolumeIds")
		alias("SnapshotId", "SnapshotIds", "SourceSnapshotId")
		alias("ImageId", "ImageIds", "SourceImageId")
		alias("VpcId", "VpcIds")
		alias("SubnetId", "SubnetIds")
		alias("AllocationId", "AllocationIds")
		alias("RouteTableId", "RouteTableIds")
		alias("InternetGatewayId", "InternetGatewayIds")
		alias("NatGatewayId", "NatGatewayIds")
		alias("LaunchTemplateId", "LaunchTemplateIds")
	case "rds":
		alias("ResourceArn", "ResourceName")
		// The service reference names resources by its own placeholders.
		alias("DbInstanceName", "DBInstanceIdentifier")
		alias("DbClusterInstanceName", "DBClusterIdentifier")
		alias("SnapshotName", "TargetDBSnapshotIdentifier", "DBSnapshotIdentifier")
		alias("ClusterSnapshotName", "TargetDBClusterSnapshotIdentifier", "DBClusterSnapshotIdentifier")
		alias("ParameterGroupName", "DBParameterGroupName")
		alias("ClusterParameterGroupName", "DBClusterParameterGroupName")
		alias("SubnetGroupName", "DBSubnetGroupName")
	case "elasticache":
		alias("ResourceArn", "ResourceName")
		alias("CacheClusterId", "PrimaryClusterId", "CacheClusterIds")
		alias("ReplicationGroupId", "ReplicationGroupIds")
		alias("CacheSecurityGroupName", "CacheSecurityGroupNames")
		alias("UserGroupId", "UserGroupIds", "UserGroupIdsToAdd", "UserGroupIdsToRemove")
		alias("UserId", "UserIds", "UserIdsToAdd", "UserIdsToRemove")
		if operation == "CopySnapshot" {
			fields["SnapshotName"] = append(stringsFrom(fields["SourceSnapshotName"]), stringsFrom(fields["TargetSnapshotName"])...)
		}
	case "ecr":
		alias("RepositoryName", "repositoryName", "repositoryNames")
		alias("Account", "registryId")
	}
	return fields
}

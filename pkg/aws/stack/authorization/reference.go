// Package authorization maps decoded operations to IAM actions and resources.
package authorization

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

//go:generate python3 generate/main.py
//go:embed reference.json
var referenceJSON []byte

type specification struct {
	Resources  map[string][]string
	Conditions []string
}

var reference = func() map[string]map[string]specification {
	var table map[string]map[string]specification
	if err := json.Unmarshal(referenceJSON, &table); err != nil {
		panic(err)
	}
	return table
}()

func Action(service, operation string) (string, bool) {
	switch service {
	case "monitoring":
		service = "cloudwatch"
	case "sso-admin":
		service = "sso"
	}
	if alternate := aliases[service][operation]; alternate != "" {
		return alternate, true
	}
	// API Gateway's management actions are HTTP methods, for both API versions.
	if route, ok := apiGatewayRoutes[service][operation]; ok {
		return "apigateway:" + route.Method, true
	}
	if _, ok := reference[service][operation]; ok || service == "cognito-idp" && CognitoTokenOperation(operation) {
		return service + ":" + operation, true
	}
	return service + ":" + operation, false
}

var aliases = map[string]map[string]string{
	"dynamodb": {
		"TransactGetItems": "dynamodb:GetItem", "TransactWriteItems": "dynamodb:PutItem",
		"ExecuteStatement": "dynamodb:PartiQLSelect", "BatchExecuteStatement": "dynamodb:PartiQLSelect", "ExecuteTransaction": "dynamodb:PartiQLSelect",
	},
	"sqs": {"SendMessageBatch": "sqs:SendMessage", "DeleteMessageBatch": "sqs:DeleteMessage", "ChangeMessageVisibilityBatch": "sqs:ChangeMessageVisibility"},
	"sns": {"PublishBatch": "sns:Publish"},
	"kms": {"ReEncrypt": "kms:ReEncryptFrom"},
	"s3": {
		"ListBuckets": "s3:ListAllMyBuckets", "HeadBucket": "s3:ListBucket", "ListObjects": "s3:ListBucket",
		"ListObjectsV2": "s3:ListBucket", "ListObjectVersions": "s3:ListBucketVersions",
		"HeadObject": "s3:GetObject", "DeleteObjects": "s3:DeleteObject", "CopyObject": "s3:PutObject",
		"CreateMultipartUpload": "s3:PutObject", "UploadPart": "s3:PutObject", "UploadPartCopy": "s3:PutObject",
		"CompleteMultipartUpload": "s3:PutObject", "ListParts": "s3:ListMultipartUploadParts",
		// Directory buckets are authorized by s3express actions.
		"CreateSession": "s3express:CreateSession", "CreateDirectoryBucket": "s3express:CreateBucket",
		"DeleteDirectoryBucket": "s3express:DeleteBucket", "ListDirectoryBuckets": "s3express:ListAllMyDirectoryBuckets",
		"GetDirectoryBucketPolicy": "s3express:GetBucketPolicy", "PutDirectoryBucketPolicy": "s3express:PutBucketPolicy",
		"DeleteDirectoryBucketPolicy": "s3express:DeleteBucketPolicy",
		// Object Lambda access points are authorized by s3-object-lambda actions.
		"ObjectLambdaGetObject": "s3-object-lambda:GetObject", "ObjectLambdaListBucket": "s3-object-lambda:ListBucket",
		// Bucket subresources whose action names differ from the operation's. S3 checks
		// a Delete* call against the matching Put* permission.
		"GetBucketCors": "s3:GetBucketCORS", "PutBucketCors": "s3:PutBucketCORS", "DeleteBucketCors": "s3:PutBucketCORS",
		"GetBucketEncryption": "s3:GetEncryptionConfiguration", "PutBucketEncryption": "s3:PutEncryptionConfiguration",
		"DeleteBucketEncryption":                      "s3:PutEncryptionConfiguration",
		"ListBucketMetricsConfigurations":             "s3:GetMetricsConfiguration",
		"GetBucketMetricsConfiguration":               "s3:GetMetricsConfiguration",
		"PutBucketMetricsConfiguration":               "s3:PutMetricsConfiguration",
		"DeleteBucketMetricsConfiguration":            "s3:PutMetricsConfiguration",
		"ListBucketIntelligentTieringConfigurations":  "s3:GetIntelligentTieringConfiguration",
		"GetBucketIntelligentTieringConfiguration":    "s3:GetIntelligentTieringConfiguration",
		"PutBucketIntelligentTieringConfiguration":    "s3:PutIntelligentTieringConfiguration",
		"DeleteBucketIntelligentTieringConfiguration": "s3:PutIntelligentTieringConfiguration",
		"GetBucketLifecycleConfiguration":             "s3:GetLifecycleConfiguration",
		"PutBucketLifecycleConfiguration":             "s3:PutLifecycleConfiguration",
		"DeleteBucketLifecycleConfiguration":          "s3:PutLifecycleConfiguration",
		"GetBucketAccelerateConfiguration":            "s3:GetAccelerateConfiguration",
		"PutBucketAccelerateConfiguration":            "s3:PutAccelerateConfiguration",
		"DeleteBucketAccelerateConfiguration":         "s3:PutAccelerateConfiguration",
		"GetBucketNotificationConfiguration":          "s3:GetBucketNotification",
		"PutBucketNotificationConfiguration":          "s3:PutBucketNotification",
		"DeleteBucketNotificationConfiguration":       "s3:PutBucketNotification",
		"GetBucketReplication":                        "s3:GetReplicationConfiguration", "PutBucketReplication": "s3:PutReplicationConfiguration",
		"DeleteBucketReplication": "s3:PutReplicationConfiguration",
		"DeleteBucketAcl":         "s3:PutBucketAcl", "DeleteBucketLogging": "s3:PutBucketLogging",
		"DeleteBucketObjectLockConfiguration": "s3:PutBucketObjectLockConfiguration",
		"DeleteBucketRequestPayment":          "s3:PutBucketRequestPayment",
		"DeleteBucketOwnershipControls":       "s3:PutBucketOwnershipControls",
		"DeleteBucketPublicAccessBlock":       "s3:PutBucketPublicAccessBlock",
		"DeleteBucketTagging":                 "s3:PutBucketTagging",
	},
	"lambda": {"Invoke": "lambda:InvokeFunction", "InvokeWithResponseStream": "lambda:InvokeFunction", "GetLayerVersionByArn": "lambda:GetLayerVersion"},
}

func InputMap(in any) map[string]any {
	if source, ok := in.(interface{ AuthorizationFields() map[string]any }); ok {
		return source.AuthorizationFields()
	}
	if m, ok := in.(map[string]any); ok {
		return m
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var result map[string]any
	json.Unmarshal(data, &result)
	return result
}

var placeholder = regexp.MustCompile(`\$\{([^}]+)\}`)

func Resources(action string, caller protocol.Caller, fields map[string]any) []string {
	service, name, _ := strings.Cut(action, ":")
	spec := reference[service][name]
	if len(spec.Resources) == 0 {
		return []string{"*"}
	}
	fields = resourceFields(service, name, fields)
	result := []string{}
	for _, names := range spec.Resources {
		for _, template := range names {
			if spec, ok := fields["EventBusName"].(string); service == "events" && ok && strings.Contains(template, ":rule/") {
				isDefault := spec == "" || spec == "default"
				if strings.Contains(template, "${EventBusName}") == isDefault {
					continue
				}
			}
			if service == "elasticloadbalancing" && name == "CreateLoadBalancer" {
				suffix := ":loadbalancer/app/"
				if fields["Type"] == "network" {
					suffix = ":loadbalancer/net/"
				}
				if !strings.Contains(template, suffix) {
					continue
				}
			}
			if !strings.HasPrefix(template, "arn:") {
				continue
			}
			// Route 53's tag operations name one resource type in the request.
			if kind, ok := fields["ResourceType"].(string); service == "route53" && ok && !strings.Contains(template, ":::"+kind+"/") {
				continue
			}
			params := placeholder.FindAllStringSubmatch(template, -1)
			// A supplied ARN carries owner, region and resource type.
			resolved := false
			for _, value := range append(append(append(stringsFrom(fields["ResourceArn"]), stringsFrom(fields["resourceArn"])...), stringsFrom(fields["ARN"])...), stringsFrom(fields["Arn"])...) {
				if fits(template, value) {
					result = append(result, value)
					resolved = true
				}
			}
			if service == "autoscaling" && resolved {
				continue
			}
			for _, param := range params {
				for _, text := range stringsFrom(fields[param[1]]) {
					if fits(template, text) {
						result = append(result, text)
					}
				}
			}
			candidates := []string{template}
			for _, param := range params {
				key := param[1]
				token := param[0]
				values := stringsFrom(fields[key])
				switch key {
				case "Partition":
					values = []string{"aws"}
				case "Region":
					values = []string{caller.Region}
				case "Account":
					if len(values) == 0 {
						values = []string{caller.Account}
					}
					if service == "ssm" && strings.Contains(template, ":document/") {
						if name, ok := fields["DocumentName"].(string); ok && strings.HasPrefix(name, "AWS-") {
							values = []string{""}
						}
					}
				case "GroupId", "LaunchConfigurationId":
					if service == "autoscaling" && len(values) == 0 {
						values = []string{"*"}
					}
				case "Id":
					// A stack's ARN ends in an ID no request carries: a call
					// naming the stack acts on stack/NAME/*, which is what
					// policies scoped to one stack match.
					if service == "cloudformation" && len(values) == 0 {
						values = []string{"*"}
					}
				}
				var updated []string
				for _, value := range values {
					if service == "ssm" && key == "InstanceId" {
						if strings.HasPrefix(value, "i-") && strings.Contains(template, ":managed-instance/") || strings.HasPrefix(value, "mi-") && strings.Contains(template, ":instance/") {
							continue
						}
					}
					if strings.HasPrefix(value, "arn:") {
						continue
					}
					for _, candidate := range candidates {
						updated = append(updated, strings.ReplaceAll(candidate, token, value))
					}
				}
				candidates = updated
			}
			result = append(result, candidates...)
		}
	}
	if len(result) == 0 {
		return []string{"*"}
	}
	slices.Sort(result)
	return slices.Compact(result)
}

func fits(template, value string) bool {
	a, err := awslocal.ParseARN(value)
	if err != nil {
		return false
	}
	t, err := awslocal.ParseARN(template)
	if err != nil || a.Service != t.Service {
		return false
	}
	// The literal resource prefix distinguishes e.g. a table from a stream.
	fragments := placeholder.Split(t.Resource, -1)
	if !strings.HasPrefix(a.Resource, fragments[0]) || !strings.HasSuffix(a.Resource, fragments[len(fragments)-1]) {
		return false
	}
	rest := a.Resource[len(fragments[0]):]
	for _, fragment := range fragments[1:] {
		_, after, found := strings.Cut(rest, fragment)
		if !found {
			return false
		}
		rest = after
	}
	if len(fragments) == 1 {
		return a.Resource == t.Resource
	}
	// Do not treat nested resource types as their parent's plain name.
	switch fragments[0] {
	case "table/":
		return len(fragments) != 2 || !strings.Contains(a.Resource[len("table/"):], "/")

	}
	return true
}

func stringsFrom(value any) []string {
	switch v := value.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []string:
		return v
	case []any:
		var result []string
		for _, item := range v {
			if text, ok := item.(string); ok && text != "" {
				result = append(result, text)
			}
		}
		return result
	}
	return nil
}

// Conditions returns generated condition keys for an IAM action.
func Conditions(action string) []string {
	service, name, _ := strings.Cut(action, ":")
	return reference[service][name].Conditions
}

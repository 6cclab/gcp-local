package template

import (
	"fmt"
	"slices"
	"strings"
)

var functionProperties = strings.Fields(`Architectures AssumeRolePolicyDocument AutoPublishAlias AutoPublishAliasAllProperties
	AutoPublishCodeSha256 CodeSigningConfigArn CodeUri DeadLetterQueue Description Environment EphemeralStorage Events
	EventInvokeConfig FileSystemConfigs FunctionName FunctionUrlConfig Handler ImageConfig ImageUri InlineCode KmsKeyArn Layers LoggingConfig
	MemorySize PackageType PermissionsBoundary Policies ProvisionedConcurrencyConfig RecursiveLoop ReservedConcurrentExecutions
	Role RolePath Runtime RuntimeManagementConfig SnapStart Tags Timeout Tracing VersionDescription VersionDeletionPolicy VpcConfig`)

// Copied unchanged from the SAM function to the Lambda function.
var functionPassthrough = strings.Fields(`Architectures CodeSigningConfigArn Description Environment EphemeralStorage
	FileSystemConfigs FunctionName Handler ImageConfig KmsKeyArn Layers LoggingConfig MemorySize PackageType RecursiveLoop
	ReservedConcurrentExecutions Runtime RuntimeManagementConfig SnapStart Timeout VpcConfig`)

var createdBySAM = Object{"Key": "lambda:createdBy", "Value": "SAM"}

const awsManagedPolicy = "arn:aws:iam::aws:policy/"

// fnContext is a SAM function while its events are expanded.
type fnContext struct {
	id    string
	name  any // what a Lambda permission or event source mapping calls the function
	arn   any // what an event target calls the function
	attrs Object
	// managed policies the events attach to the generated execution role.
	managed []any
	// invokePolicies are the inline policies EventInvokeConfig destinations add to the role.
	invokePolicies []any
}

func (s *sam) function(id string, r Object) error {
	props := s.withGlobals("Function", obj(r["Properties"]))
	if props == nil {
		props = Object{}
	}
	if err := checkProperties(id, "AWS::Serverless::Function", props, functionProperties...); err != nil {
		return err
	}
	if _, ok := props["DeploymentPreference"]; ok {
		return samError(id, "aws-local doesn't support the DeploymentPreference property of AWS::Serverless::Function. It needs CodeDeploy to shift traffic between versions, and aws-local doesn't emulate CodeDeploy.")
	}
	lambda := Object{}
	for _, name := range functionPassthrough {
		if v, ok := props[name]; ok {
			lambda[name] = v
		}
	}
	code, err := functionCode(id, props)
	if err != nil {
		return err
	}
	lambda["Code"] = code
	if lambda["PackageType"] != "Image" && props["ImageUri"] == nil && (props["Handler"] == nil || props["Runtime"] == nil) {
		return samError(id, "Runtime and Handler needs to be present when PackageType is of type `Zip`")
	}
	if props["ImageUri"] != nil && lambda["PackageType"] == nil {
		lambda["PackageType"] = "Image"
	}
	if tracing := props["Tracing"]; tracing != nil && tracing != "Disabled" {
		lambda["TracingConfig"] = Object{"Mode": tracing}
	}
	if dlq := obj(props["DeadLetterQueue"]); dlq != nil {
		lambda["DeadLetterConfig"] = Object{"TargetArn": dlq["TargetArn"]}
	}
	lambda["Tags"] = tagList(props["Tags"], createdBySAM)

	f := &fnContext{id: id, name: ref(id), arn: attr(id, "Arn"), attrs: attributes(r, passAttributes...)}
	userRole := props["Role"]
	if userRole != nil {
		lambda["Role"] = userRole
	} else {
		lambda["Role"] = attr(id+"Role", "Arn")
	}

	var aliasName, aliasID string
	if alias, ok := props["AutoPublishAlias"]; ok {
		name, isString := alias.(string)
		if !isString || name == "" {
			return samError(id, "AutoPublishAlias must be a plain alias name.")
		}
		if hash, ok := props["AutoPublishCodeSha256"].(string); ok && hash != "" {
			// Lambda publishes no new version when the code is unchanged, so the hash goes in the description.
			switch description := lambda["Description"].(type) {
			case nil:
				lambda["Description"] = hash
			case string:
				lambda["Description"] = description + " " + hash
			default:
				lambda["Description"] = Object{"Fn::Join": []any{" ", []any{description, hash}}}
			}
		}
		versionID := id + "Version" + versionHash(lambda, props)
		version := Object{"FunctionName": ref(id)}
		if v := props["VersionDescription"]; v != nil {
			version["Description"] = v
		}
		policy := props["VersionDeletionPolicy"]
		if policy == nil {
			policy = "Retain"
		}
		aliasName, aliasID = name, id+"Alias"+strings.NewReplacer("-", "D", "_", "U").Replace(name)
		aliasProps := Object{"Name": name, "FunctionName": ref(id), "FunctionVersion": attr(versionID, "Version")}
		if v := props["ProvisionedConcurrencyConfig"]; v != nil {
			aliasProps["ProvisionedConcurrencyConfig"] = v
		}
		if err := s.add(versionID, "AWS::Lambda::Version", version, Object{"DeletionPolicy": policy}, attributes(r, "Condition")); err != nil {
			return err
		}
		if err := s.add(aliasID, "AWS::Lambda::Alias", aliasProps, f.attrs); err != nil {
			return err
		}
		f.name, f.arn = ref(aliasID), ref(aliasID)
	} else if props["ProvisionedConcurrencyConfig"] != nil {
		return samError(id, "ProvisionedConcurrencyConfig needs AutoPublishAlias.")
	}

	if err := s.functionURL(f, props); err != nil {
		return err
	}
	if err := s.eventInvokeConfig(f, props, aliasName, aliasID); err != nil {
		return err
	}
	events := obj(props["Events"])
	for _, name := range Keys(events) {
		event := obj(events[name])
		if err := s.event(f, name, String(event["Type"]), obj(event["Properties"])); err != nil {
			return err
		}
	}

	if userRole == nil {
		role, err := s.executionRole(f, props, lambda)
		if err != nil {
			return err
		}
		if err := s.add(id+"Role", "AWS::IAM::Role", role, f.attrs); err != nil {
			return err
		}
	}
	return s.add(id, "AWS::Lambda::Function", lambda, attributes(r, mainAttributes...))
}

// versionHash is the suffix of a function version's logical ID, as the SAM
// translator makes it. It is AutoPublishCodeSha256's first ten characters
// when the template gives one. Otherwise it hashes the function's code
// location, environment and memory size (and SnapStart, when on), or, with
// AutoPublishAliasAllProperties, all of the function's properties.
func versionHash(lambda, props Object) string {
	if hash, ok := props["AutoPublishCodeSha256"].(string); ok && hash != "" {
		return hash[:min(10, len(hash))]
	}
	var data Object
	if all, _ := props["AutoPublishAliasAllProperties"].(bool); all {
		// The role SAM generates is made after the version, so it isn't hashed.
		data = Object{}
		for k, v := range lambda {
			data[k] = v
		}
		if props["Role"] == nil {
			delete(data, "Role")
		}
	} else {
		data = Object{}
		for k, v := range obj(lambda["Code"]) {
			data[k] = v
		}
		for k, v := range obj(lambda["Environment"]) {
			data[k] = v
		}
		if memory := lambda["MemorySize"]; memory != nil && memory != 0 && memory != 0.0 {
			data["MemorySize"] = memory
		}
		if snap := obj(lambda["SnapStart"]); snap != nil && snap["ApplyOn"] != nil && snap["ApplyOn"] != "None" {
			data["SnapStart"] = snap
		}
	}
	if len(data) == 0 {
		return ""
	}
	return digest10(data)
}

func functionCode(id string, props Object) (Object, error) {
	switch {
	case props["InlineCode"] != nil:
		return Object{"ZipFile": props["InlineCode"]}, nil
	case props["ImageUri"] != nil:
		return Object{"ImageUri": props["ImageUri"]}, nil
	case props["CodeUri"] != nil:
		return s3Location(id, "CodeUri", props["CodeUri"], "S3Bucket", "S3Key", "S3ObjectVersion")
	}
	return nil, samError(id, "Either 'InlineCode', 'CodeUri' or 'ImageUri' must be set.")
}

func (s *sam) functionURL(f *fnContext, props Object) error {
	config := obj(props["FunctionUrlConfig"])
	if config == nil {
		return nil
	}
	auth := config["AuthType"]
	if auth == nil {
		return samError(f.id, "FunctionUrlConfig needs an AuthType.")
	}
	url := Object{"AuthType": auth, "TargetFunctionArn": f.name}
	for _, name := range []string{"Cors", "InvokeMode"} {
		if v := config[name]; v != nil {
			url[name] = v
		}
	}
	if alias, ok := f.name.(Object); ok && alias["Ref"] != f.id {
		url["Qualifier"] = props["AutoPublishAlias"]
		url["TargetFunctionArn"] = ref(f.id)
	}
	if err := s.add(f.id+"Url", "AWS::Lambda::Url", url, f.attrs); err != nil {
		return err
	}
	if auth == "NONE" {
		return s.add(f.id+"UrlPublicPermissions", "AWS::Lambda::Permission", Object{
			"Action": "lambda:InvokeFunctionUrl", "FunctionName": f.name, "Principal": "*", "FunctionUrlAuthType": "NONE",
		}, f.attrs)
	}
	return nil
}

func lambdaTrust(service string) Object {
	return Object{"Version": "2012-10-17", "Statement": []any{Object{
		"Action": []any{"sts:AssumeRole"}, "Effect": "Allow", "Principal": Object{"Service": []any{service}},
	}}}
}

// executionRole is the <Function>Role SAM creates when a function has no Role.
func (s *sam) executionRole(f *fnContext, props, lambda Object) (Object, error) {
	trust := props["AssumeRolePolicyDocument"]
	if trust == nil {
		trust = lambdaTrust("lambda.amazonaws.com")
	}
	managed := []any{awsManagedPolicy + "service-role/AWSLambdaBasicExecutionRole"}
	if tracing := props["Tracing"]; tracing != nil && tracing != "Disabled" {
		managed = append(managed, awsManagedPolicy+"AWSXrayWriteOnlyAccess")
	}
	if props["VpcConfig"] != nil {
		managed = append(managed, awsManagedPolicy+"service-role/AWSLambdaVPCAccessExecutionRole")
	}
	var inline []any
	if dlq := obj(props["DeadLetterQueue"]); dlq != nil {
		action := map[string]string{"SQS": "sqs:SendMessage", "SNS": "sns:Publish"}[String(dlq["Type"])]
		if action == "" {
			return nil, samError(f.id, "DeadLetterQueue Type must be SQS or SNS.")
		}
		inline = append(inline, Object{"PolicyName": "DeadLetterQueuePolicy", "PolicyDocument": Object{
			"Version": "2012-10-17", "Statement": []any{Object{"Action": action, "Resource": dlq["TargetArn"], "Effect": "Allow"}},
		}})
	}
	inline = append(inline, f.invokePolicies...)
	roleID := f.id + "Role"
	managed, inline, err := s.rolePolicies(f.id, roleID, props["Policies"], managed, inline)
	if err != nil {
		return nil, err
	}
	for _, arn := range f.managed {
		if !slices.Contains(managed, arn) {
			managed = append(managed, arn)
		}
	}
	role := Object{"AssumeRolePolicyDocument": trust, "ManagedPolicyArns": managed, "Tags": []any{createdBySAM}}
	if len(inline) > 0 {
		role["Policies"] = inline
	}
	if v := props["PermissionsBoundary"]; v != nil {
		role["PermissionsBoundary"] = v
	}
	if v := props["RolePath"]; v != nil {
		role["Path"] = v
	}
	return role, nil
}

// rolePolicies sorts a Policies property into managed policy ARNs and inline
// policies, as SAM does: a string is a managed policy, an object with
// Statement is an inline policy, and one with a policy template's name
// expands that template.
func (s *sam) rolePolicies(id, roleID string, policies any, managed, inline []any) ([]any, []any, error) {
	entries := list(policies)
	if isIntrinsic(policies) {
		entries = []any{policies}
	}
	for index, entry := range entries {
		switch entry := entry.(type) {
		case string:
			arn := managedPolicyARN(entry)
			if !slices.Contains(managed, any(arn)) {
				managed = append(managed, arn)
			}
		case map[string]any:
			document := entry
			switch {
			case entry["Statement"] != nil:
			case isIntrinsic(entry):
				managed = append(managed, entry)
				continue
			case len(entry) == 1:
				name := Keys(entry)[0]
				expanded, err := expandPolicyTemplate(name, obj(entry[name]))
				if err != nil {
					return nil, nil, samError(id, "Policy at index %d in the 'Policies' property is not valid. %s", index, err)
				}
				document = expanded
			default:
				return nil, nil, samError(id, "Policy at index %d in the 'Policies' property is not valid.", index)
			}
			inline = append(inline, Object{"PolicyName": fmt.Sprintf("%sPolicy%d", roleID, index), "PolicyDocument": document})
		default:
			return nil, nil, samError(id, "Policy at index %d in the 'Policies' property is not valid.", index)
		}
	}
	return managed, inline, nil
}

var serviceRolePolicies = strings.Fields(`AWSLambdaBasicExecutionRole AWSLambdaSQSQueueExecutionRole AWSLambdaDynamoDBExecutionRole
	AWSLambdaKinesisExecutionRole AWSLambdaVPCAccessExecutionRole AWSLambdaMSKExecutionRole AWSLambdaRole AWSConfigRulesExecutionRole`)

func managedPolicyARN(name string) string {
	if strings.HasPrefix(name, "arn:") {
		return name
	}
	if slices.Contains(serviceRolePolicies, name) {
		return awsManagedPolicy + "service-role/" + name
	}
	return awsManagedPolicy + name
}

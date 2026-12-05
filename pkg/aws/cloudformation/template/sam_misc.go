package template

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// The policy templates are from the SAM translator
// (samtranslator/policy_templates_data/policy_templates.json), Apache 2.0.
//
//go:embed sam_policy_templates.json
var policyTemplateData []byte

type policyTemplate struct {
	Definition Object
	Parameters []string
}

var policyTemplates = func() map[string]policyTemplate {
	var templates map[string]policyTemplate
	if err := json.Unmarshal(policyTemplateData, &templates); err != nil {
		panic(err)
	}
	return templates
}()

// expandPolicyTemplate fills in one of SAM's policy templates, such as
// SQSPollerPolicy, with the parameters the template gave it.
func expandPolicyTemplate(name string, params Object) (Object, error) {
	template, ok := policyTemplates[name]
	if !ok {
		return nil, fmt.Errorf("'%s' is not a known policy template.", name)
	}
	for _, parameter := range template.Parameters {
		if params[parameter] == nil {
			return nil, fmt.Errorf("Must specify valid parameter values for policy template '%s'. Missing '%s'.", name, parameter)
		}
	}
	for key := range params {
		if !slices.Contains(template.Parameters, key) {
			return nil, fmt.Errorf("Must specify valid parameter values for policy template '%s'. '%s' isn't one of its parameters.", name, key)
		}
	}
	return fillPolicy(template.Definition, params).(Object), nil
}

func fillPolicy(v any, params Object) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = fillPolicy(item, params)
		}
		return out
	case map[string]any:
		if name, ok := v["Ref"].(string); ok && len(v) == 1 {
			if value, found := params[name]; found {
				return value
			}
		}
		out := make(Object, len(v))
		for key, item := range v {
			out[key] = fillPolicy(item, params)
		}
		return out
	}
	return v
}

func (s *sam) simpleTable(id string, r Object) error {
	props := s.withGlobals("SimpleTable", obj(r["Properties"]))
	if err := checkProperties(id, "AWS::Serverless::SimpleTable", props, "PointInTimeRecoverySpecification", "PrimaryKey", "ProvisionedThroughput", "SSESpecification", "TableName", "Tags"); err != nil {
		return err
	}
	key := obj(props["PrimaryKey"])
	name, kind := any("id"), any("String")
	if key != nil {
		if key["Name"] == nil || key["Type"] == nil {
			return samError(id, "PrimaryKey needs a Name and a Type.")
		}
		name, kind = key["Name"], key["Type"]
	}
	attributeType := map[string]string{"String": "S", "Number": "N", "Binary": "B"}[String(kind)]
	if attributeType == "" {
		return samError(id, "PrimaryKey Type must be String, Number or Binary.")
	}
	table := Object{
		"AttributeDefinitions": []any{Object{"AttributeName": name, "AttributeType": attributeType}},
		"KeySchema":            []any{Object{"AttributeName": name, "KeyType": "HASH"}},
	}
	if throughput := props["ProvisionedThroughput"]; throughput != nil {
		table["ProvisionedThroughput"] = throughput
	} else {
		table["BillingMode"] = "PAY_PER_REQUEST"
	}
	for _, property := range []string{"TableName", "SSESpecification", "PointInTimeRecoverySpecification"} {
		if v := props[property]; v != nil {
			table[property] = v
		}
	}
	if tags := tagList(props["Tags"]); len(tags) > 0 {
		table["Tags"] = tags
	}
	return s.add(id, "AWS::DynamoDB::Table", table, attributes(r, mainAttributes...))
}

func (s *sam) layerVersion(id string, r Object) error {
	props := obj(r["Properties"])
	if err := checkProperties(id, "AWS::Serverless::LayerVersion", props, "CompatibleArchitectures", "CompatibleRuntimes", "ContentUri", "Description", "LayerName", "LicenseInfo", "RetentionPolicy"); err != nil {
		return err
	}
	content, err := s3Location(id, "ContentUri", props["ContentUri"], "S3Bucket", "S3Key", "S3ObjectVersion")
	if err != nil {
		return err
	}
	layer := Object{"Content": content, "LayerName": id}
	if v := props["LayerName"]; v != nil {
		layer["LayerName"] = v
	}
	for _, property := range []string{"Description", "CompatibleRuntimes", "CompatibleArchitectures", "LicenseInfo"} {
		if v := props[property]; v != nil {
			layer[property] = v
		}
	}
	newID := id + digest10(content)
	s.renames[id] = newID
	attrs := attributes(r, mainAttributes...)
	switch policy := props["RetentionPolicy"]; policy {
	case nil, "Retain":
		attrs["DeletionPolicy"] = "Retain"
	case "Delete":
	default:
		return samError(id, "RetentionPolicy must be Retain or Delete.")
	}
	return s.add(newID, "AWS::Lambda::LayerVersion", layer, attrs)
}

func (s *sam) stateMachine(id string, r Object) error {
	props := s.withGlobals("StateMachine", obj(r["Properties"]))
	if err := checkProperties(id, "AWS::Serverless::StateMachine", props, "Definition", "DefinitionSubstitutions", "DefinitionUri", "Events", "Logging",
		"Name", "PermissionsBoundary", "Policies", "Role", "RolePath", "Tags", "Tracing", "Type"); err != nil {
		return err
	}
	machine := Object{}
	switch {
	case props["Definition"] != nil && props["DefinitionUri"] != nil:
		return samError(id, "Specify either 'Definition' or 'DefinitionUri' and not both.")
	case props["Definition"] != nil:
		machine["DefinitionString"] = Object{"Fn::ToJsonString": props["Definition"]}
	case props["DefinitionUri"] != nil:
		location, err := s3Location(id, "DefinitionUri", props["DefinitionUri"], "Bucket", "Key", "Version")
		if err != nil {
			return err
		}
		machine["DefinitionS3Location"] = location
	default:
		return samError(id, "Either 'Definition' or 'DefinitionUri' must be set.")
	}
	for property, to := range map[string]string{"DefinitionSubstitutions": "DefinitionSubstitutions", "Name": "StateMachineName", "Type": "StateMachineType",
		"Logging": "LoggingConfiguration"} {
		if v := props[property]; v != nil {
			machine[to] = v
		}
	}
	if tracing := props["Tracing"]; tracing != nil {
		machine["TracingConfiguration"] = tracing
	}
	machine["Tags"] = tagList(props["Tags"], Object{"Key": "stateMachine:createdBy", "Value": "SAM"})
	attrs := attributes(r, passAttributes...)
	if role := props["Role"]; role != nil {
		machine["RoleArn"] = role
	} else {
		roleID := id + "Role"
		managed, inline, err := s.rolePolicies(id, roleID, props["Policies"], []any{}, nil)
		if err != nil {
			return err
		}
		role := Object{"AssumeRolePolicyDocument": lambdaTrust("states.amazonaws.com"), "ManagedPolicyArns": managed, "Tags": []any{Object{"Key": "stateMachine:createdBy", "Value": "SAM"}}}
		if len(inline) > 0 {
			role["Policies"] = inline
		}
		if v := props["PermissionsBoundary"]; v != nil {
			role["PermissionsBoundary"] = v
		}
		if v := props["RolePath"]; v != nil {
			role["Path"] = v
		}
		if err := s.add(roleID, "AWS::IAM::Role", role, attrs); err != nil {
			return err
		}
		machine["RoleArn"] = attr(roleID, "Arn")
	}
	events := obj(props["Events"])
	for _, name := range Keys(events) {
		event := obj(events[name])
		if err := s.stateMachineEvent(id, name, String(event["Type"]), obj(event["Properties"]), attrs); err != nil {
			return err
		}
	}
	return s.add(id, "AWS::StepFunctions::StateMachine", machine, attributes(r, mainAttributes...))
}

func (s *sam) stateMachineEvent(id, name, kind string, p, attrs Object) error {
	eventID := id + name
	rule := Object{}
	switch kind {
	case "Schedule":
		if p["Schedule"] == nil {
			return eventError(id, name, "Missing required property 'Schedule'.")
		}
		rule["ScheduleExpression"] = p["Schedule"]
		for key, to := range map[string]string{"Name": "Name", "Description": "Description"} {
			if v := p[key]; v != nil {
				rule[to] = v
			}
		}
	case "EventBridgeRule", "CloudWatchEvent":
		if p["Pattern"] == nil {
			return eventError(id, name, "Missing required property 'Pattern'.")
		}
		rule["EventPattern"] = p["Pattern"]
		if v := p["EventBusName"]; v != nil {
			rule["EventBusName"] = v
		}
		if v := p["RuleName"]; v != nil {
			rule["Name"] = v
		}
	default:
		return eventError(id, name, "aws-local doesn't support %s events on a state machine.", kind)
	}
	if err := ruleState(id, name, p, rule); err != nil {
		return err
	}
	roleID := eventID + "Role"
	rule["Targets"] = []any{merge(Object{"Arn": ref(id), "Id": eventID + "StepFunctionsTarget", "RoleArn": attr(roleID, "Arn")}, pick(p, "Input", "InputPath"))}
	role := Object{"AssumeRolePolicyDocument": lambdaTrust("events.amazonaws.com"), "Policies": []any{Object{
		"PolicyName": roleID + "Policy", "PolicyDocument": Object{"Version": "2012-10-17", "Statement": []any{Object{
			"Action": "states:StartExecution", "Effect": "Allow", "Resource": ref(id)}}},
	}}}
	if err := s.add(roleID, "AWS::IAM::Role", role, attrs); err != nil {
		return err
	}
	return s.add(eventID, "AWS::Events::Rule", rule, attrs)
}

var s3Read = strings.Fields(`s3:GetObject s3:GetObjectAcl s3:GetObjectLegalHold s3:GetObjectRetention s3:GetObjectTorrent s3:GetObjectVersion
	s3:GetObjectVersionAcl s3:GetObjectVersionForReplication s3:GetObjectVersionTorrent s3:ListBucket s3:ListBucketMultipartUploads
	s3:ListBucketVersions s3:ListMultipartUploadParts`)

type connectorDestination struct {
	actions map[string][]string
	arns    func(id string) []any
}

var connectorDestinations = map[string]connectorDestination{
	"AWS::SQS::Queue": {
		actions: map[string][]string{"Read": {"sqs:ReceiveMessage", "sqs:GetQueueAttributes"}, "Write": {"sqs:SendMessage", "sqs:SendMessageBatch"}},
		arns:    func(id string) []any { return []any{attr(id, "Arn")} },
	},
	"AWS::SNS::Topic": {
		actions: map[string][]string{"Write": {"sns:Publish"}},
		arns:    func(id string) []any { return []any{ref(id)} },
	},
	"AWS::DynamoDB::Table": {
		actions: map[string][]string{
			"Read":  {"dynamodb:GetItem", "dynamodb:Query", "dynamodb:Scan", "dynamodb:BatchGetItem", "dynamodb:ConditionCheckItem", "dynamodb:PartiQLSelect"},
			"Write": {"dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem", "dynamodb:BatchWriteItem", "dynamodb:PartiQLDelete", "dynamodb:PartiQLInsert", "dynamodb:PartiQLUpdate"},
		},
		arns: func(id string) []any {
			return []any{attr(id, "Arn"), Object{"Fn::Sub": "${" + id + ".Arn}/index/*"}}
		},
	},
	"AWS::S3::Bucket": {
		actions: map[string][]string{
			"Read":  s3Read,
			"Write": {"s3:AbortMultipartUpload", "s3:DeleteObject", "s3:DeleteObjectVersion", "s3:PutObject", "s3:PutObjectLegalHold", "s3:PutObjectRetention", "s3:RestoreObject"},
		},
		arns: func(id string) []any { return []any{attr(id, "Arn"), Object{"Fn::Sub": "${" + id + ".Arn}/*"}} },
	},
	"AWS::Lambda::Function": {
		actions: map[string][]string{"Write": {"lambda:InvokeFunction"}},
		arns:    func(id string) []any { return []any{attr(id, "Arn")} },
	},
	"AWS::StepFunctions::StateMachine": {
		actions: map[string][]string{"Read": {"states:DescribeStateMachine", "states:ListExecutions"}, "Write": {"states:StartExecution"}},
		arns:    func(id string) []any { return []any{ref(id)} },
	},
}

// connector turns an AWS::Serverless::Connector into the managed policy that
// grants the source's execution role access to the destination.
func (s *sam) connector(id string, r Object) error {
	props := obj(r["Properties"])
	if err := checkProperties(id, "AWS::Serverless::Connector", props, "Source", "Destination", "Permissions"); err != nil {
		return err
	}
	resourceID := func(side string, v any) (string, error) {
		given, _ := obj(v)["Id"].(string)
		if given == "" || len(obj(v)) != 1 {
			return "", samError(id, "aws-local only supports a %s that is {Id: <logical ID of a resource in this template>}.", side)
		}
		if s.in[given] == nil {
			return "", samError(id, "The %s %s isn't a resource in this template.", side, given)
		}
		return given, nil
	}
	source, err := resourceID("Source", props["Source"])
	if err != nil {
		return err
	}
	roleID := source + "Role"
	if kind := String(obj(s.in[source])["Type"]); (kind != "AWS::Serverless::Function" && kind != "AWS::Serverless::StateMachine") || s.out[roleID] == nil {
		return samError(id, "aws-local supports a Source that is an AWS::Serverless::Function or AWS::Serverless::StateMachine whose execution role SAM generates.")
	}
	permissions := list(props["Permissions"])
	if len(permissions) == 0 {
		return samError(id, "Missing required property 'Permissions'.")
	}
	var destinations []any
	for _, item := range list(props["Destination"]) {
		destination, err := resourceID("Destination", item)
		if err != nil {
			return err
		}
		kind := String(obj(s.in[destination])["Type"])
		if mapped, ok := map[string]string{"AWS::Serverless::Function": "AWS::Lambda::Function", "AWS::Serverless::SimpleTable": "AWS::DynamoDB::Table",
			"AWS::Serverless::StateMachine": "AWS::StepFunctions::StateMachine"}[kind]; ok {
			kind = mapped
		}
		profile, ok := connectorDestinations[kind]
		if !ok {
			return samError(id, "aws-local doesn't support a Connector Destination of type %s.", kind)
		}
		var actions []any
		for _, permission := range permissions {
			granted, ok := profile.actions[String(permission)]
			if !ok {
				return samError(id, "A %s Destination doesn't support the %v permission.", kind, permission)
			}
			for _, action := range granted {
				actions = append(actions, action)
			}
		}
		destinations = append(destinations, Object{"Effect": "Allow", "Action": actions, "Resource": profile.arns(destination)})
	}
	if len(destinations) == 0 {
		return samError(id, "Missing required property 'Destination'.")
	}
	return s.add(id+"Policy", "AWS::IAM::ManagedPolicy", Object{
		"PolicyDocument": Object{"Version": "2012-10-17", "Statement": destinations},
		"Roles":          []any{ref(roleID)},
	}, attributes(r, passAttributes...))
}

package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
)

func parameter() Provider {
	p := operation{service: "ssm", create: "PutParameter", read: "GetParameter", remove: "DeleteParameter", name: "Name",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "AllowedPattern DataType Description Tier Type")
			in["Name"], in["Value"], in["Tags"] = name, str(p, "Value"), tagList(p["Tags"])
			if v, ok := p["Policies"]; ok {
				in["Policies"] = jsonText(v)
			}
			return in
		},
		result: func(ctx context.Context, name string, p, _ Object) State {
			return state(name, name, Object{"Type": p["Type"], "Value": p["Value"], "Arn": arn(ctx, "ssm", "parameter/"+strings.TrimPrefix(name, "/"))})
		},
		readResult: func(out, _ Object) Object { v, _ := out["Parameter"].(Object); return v },
	}.provider()
	p.ReplaceOn = []string{"Name"}
	p.Update = func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
		in := pick(p, "AllowedPattern DataType Description Tier Type")
		in["Name"], in["Value"], in["Overwrite"] = s.Name, str(p, "Value"), true
		if v, ok := p["Policies"]; ok {
			in["Policies"] = jsonText(v)
		}
		_, err := c.Call(ctx, "ssm", "PutParameter", in)
		if err == nil {
			s.Attributes = Object{"Type": p["Type"], "Value": p["Value"], "Arn": arn(ctx, "ssm", "parameter/"+strings.TrimPrefix(s.Name, "/"))}
			err = syncTags(ctx, c, "ssm", "AddTagsToResource", "RemoveTagsFromResource", Object{"ResourceType": "Parameter", "ResourceId": s.Name}, old, p, true)
		}
		return s, err
	}
	return p
}

func tagList(v any) any {
	if m, ok := v.(Object); ok {
		list := make([]Object, 0, len(m))
		for _, k := range template.Keys(m) {
			list = append(list, Object{"Key": k, "Value": m[k]})
		}
		return list
	}
	return v
}

func secret() Provider {
	input := func(ctx context.Context, c Client, p Object) (Object, error) {
		in := pick(p, "Description KmsKeyId SecretString Tags")
		if generated, ok := p["GenerateSecretString"].(Object); ok {
			out, err := c.Call(ctx, "secretsmanager", "GetRandomPassword", pick(generated, "ExcludeCharacters ExcludeLowercase ExcludeNumbers ExcludePunctuation ExcludeUppercase IncludeSpace PasswordLength RequireEachIncludedType"))
			if err != nil {
				return nil, err
			}
			in["SecretString"] = out["RandomPassword"]
			if raw, ok := generated["SecretStringTemplate"]; ok {
				var object Object
				if err := json.Unmarshal([]byte(jsonText(raw)), &object); err != nil {
					return nil, err
				}
				if object == nil {
					return nil, fmt.Errorf("SecretStringTemplate must contain a JSON object")
				}
				key := str(generated, "GenerateStringKey")
				if key == "" {
					return nil, fmt.Errorf("GenerateStringKey is required with SecretStringTemplate")
				}
				object[key] = out["RandomPassword"]
				in["SecretString"] = jsonText(object)
			}
		}
		return in, nil
	}
	return Provider{NameProperty: "Name", ReplaceOn: []string{"Name"},
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			in, err := input(ctx, c, p)
			if err != nil {
				return State{}, err
			}
			in["Name"] = name
			if v, ok := p["ReplicaRegions"].([]any); ok {
				var replicas []Object
				for _, item := range v {
					replica, _ := item.(Object)
					replicas = append(replicas, Object{"Region": replica["Region"], "KmsKeyId": replica["KmsKeyId"]})
				}
				in["AddReplicaRegions"] = replicas
			}
			out, err := c.Call(ctx, "secretsmanager", "CreateSecret", in)
			ref := str(out, "ARN")
			return state(name, ref, Object{"Id": ref}), err
		},
		Read: func(ctx context.Context, c Client, s State, _ Object) (Object, error) {
			return c.Call(ctx, "secretsmanager", "DescribeSecret", Object{"SecretId": s.Ref})
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			effective := pick(p, "Description KmsKeyId SecretString GenerateSecretString")
			if equal(old["GenerateSecretString"], p["GenerateSecretString"]) {
				delete(effective, "GenerateSecretString")
			}
			if equal(old["SecretString"], p["SecretString"]) {
				delete(effective, "SecretString")
			}
			in, err := input(ctx, c, effective)
			if err != nil {
				return s, err
			}
			in["SecretId"] = s.Ref
			_, err = c.Call(ctx, "secretsmanager", "UpdateSecret", in)
			return s, err
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "secretsmanager", "DeleteSecret", Object{"SecretId": s.Ref, "ForceDeleteWithoutRecovery": true})
			return err
		},
	}
}

func dynamoTable() Provider {
	const fields = "AttributeDefinitions BillingMode DeletionProtectionEnabled GlobalSecondaryIndexes KeySchema LocalSecondaryIndexes OnDemandThroughput ProvisionedThroughput SSESpecification StreamSpecification TableClass Tags WarmThroughput"
	ttl := func(ctx context.Context, c Client, name string, p Object) error {
		spec, ok := p["TimeToLiveSpecification"]
		if !ok {
			return nil
		}
		_, err := c.Call(ctx, "dynamodb", "UpdateTimeToLive", Object{"TableName": name, "TimeToLiveSpecification": spec})
		return err
	}
	recovery := func(ctx context.Context, c Client, name string, old, next Object) error {
		before, want := old["PointInTimeRecoverySpecification"], next["PointInTimeRecoverySpecification"]
		if equal(before, want) {
			return nil
		}
		if want == nil {
			want = Object{"PointInTimeRecoveryEnabled": false}
		}
		_, err := c.Call(ctx, "dynamodb", "UpdateContinuousBackups", Object{"TableName": name, "PointInTimeRecoverySpecification": want})
		return err
	}
	p := operation{service: "dynamodb", create: "CreateTable", read: "DescribeTable", remove: "DeleteTable", name: "TableName", fields: fields,
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, fields)
			in["TableName"] = name
			if spec, ok := in["StreamSpecification"].(Object); ok {
				in["StreamSpecification"] = Object{"StreamEnabled": true, "StreamViewType": spec["StreamViewType"]}
			}
			if v, ok := p["ResourcePolicy"]; ok {
				in["ResourcePolicy"] = jsonText(v)
			}
			return in
		},
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, name, Object{"Arn": nested(out, "TableDescription.TableArn"), "StreamArn": nested(out, "TableDescription.LatestStreamArn")})
		},
		readResult: func(out, _ Object) Object { v, _ := out["Table"].(Object); return v },
	}.provider()
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		if err := recovery(ctx, c, name, nil, props); err != nil {
			return s, err
		}
		return s, ttl(ctx, c, name, props)
	}
	p.ReplaceOn = []string{"TableName", "KeySchema", "LocalSecondaryIndexes", "ImportSourceSpecification"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		in := Object{"TableName": s.Name}
		for k, v := range pick(props, "BillingMode DeletionProtectionEnabled OnDemandThroughput ProvisionedThroughput SSESpecification StreamSpecification TableClass WarmThroughput") {
			if !equal(old[k], v) {
				in[k] = v
			}
		}
		if old["StreamSpecification"] != nil && props["StreamSpecification"] == nil {
			in["StreamSpecification"] = Object{"StreamEnabled": false}
		}
		if spec, ok := in["StreamSpecification"].(Object); ok {
			in["StreamSpecification"] = Object{"StreamEnabled": true, "StreamViewType": spec["StreamViewType"]}
			if spec["StreamEnabled"] == false {
				in["StreamSpecification"] = spec
			}
		}
		byName := func(v any) map[string]Object {
			result := map[string]Object{}
			list, _ := v.([]any)
			for _, item := range list {
				row, _ := item.(Object)
				result[str(row, "IndexName")] = row
			}
			return result
		}
		before, after := byName(old["GlobalSecondaryIndexes"]), byName(props["GlobalSecondaryIndexes"])
		for _, name := range template.Keys(before) {
			index := after[name]
			if index == nil || !equal(pick(before[name], "KeySchema Projection"), pick(index, "KeySchema Projection")) {
				if _, err := c.Call(ctx, "dynamodb", "UpdateTable", Object{"TableName": s.Name, "GlobalSecondaryIndexUpdates": []Object{{"Delete": Object{"IndexName": name}}}}); err != nil {
					return s, err
				}
				delete(before, name)
			}
		}
		for _, name := range template.Keys(after) {
			index := after[name]
			var action Object
			if before[name] == nil {
				action = Object{"Create": index}
			} else if !equal(before[name]["ProvisionedThroughput"], index["ProvisionedThroughput"]) {
				action = Object{"Update": pick(index, "IndexName ProvisionedThroughput")}
			}
			if action != nil {
				if _, err := c.Call(ctx, "dynamodb", "UpdateTable", Object{"TableName": s.Name, "AttributeDefinitions": props["AttributeDefinitions"], "GlobalSecondaryIndexUpdates": []Object{action}}); err != nil {
					return s, err
				}
			}
		}
		if len(in) > 1 {
			out, err := c.Call(ctx, "dynamodb", "UpdateTable", in)
			if err != nil {
				return s, err
			}
			s.Attributes = Object{"Arn": nested(out, "TableDescription.TableArn"), "StreamArn": nested(out, "TableDescription.LatestStreamArn")}
		}
		if err := recovery(ctx, c, s.Name, old, props); err != nil {
			return s, err
		}
		if err := syncTags(ctx, c, "dynamodb", "TagResource", "UntagResource", Object{"ResourceArn": s.Attributes["Arn"]}, old, props, true); err != nil {
			return s, err
		}
		if !equal(old["TimeToLiveSpecification"], props["TimeToLiveSpecification"]) {
			if v, ok := old["TimeToLiveSpecification"].(Object); ok && props["TimeToLiveSpecification"] == nil {
				return s, ttl(ctx, c, s.Name, Object{"TimeToLiveSpecification": Object{"AttributeName": v["AttributeName"], "Enabled": false}})
			}
			return s, ttl(ctx, c, s.Name, props)
		}
		return s, nil
	}
	return p
}

func kmsKey() Provider {
	p := operation{service: "kms", create: "CreateKey", read: "DescribeKey", remove: "ScheduleKeyDeletion",
		build: func(_ context.Context, _ string, p Object) Object {
			in := pick(p, "Description KeySpec KeyUsage MultiRegion Origin BypassPolicyLockoutSafetyCheck Tags")
			if policy, ok := p["KeyPolicy"]; ok {
				in["Policy"] = jsonText(policy)
			}
			if list, ok := in["Tags"].([]any); ok {
				var tags []Object
				for _, v := range list {
					item, _ := v.(Object)
					tags = append(tags, Object{"TagKey": item["Key"], "TagValue": item["Value"]})
				}
				in["Tags"] = tags
			}
			return in
		},
		target: func(s State, _ Object) Object { return Object{"KeyId": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, str(out, "KeyMetadata.KeyId"), Object{"Arn": nested(out, "KeyMetadata.Arn"), "KeyId": nested(out, "KeyMetadata.KeyId")})
		},
		readResult: func(out, _ Object) Object { v, _ := out["KeyMetadata"].(Object); return v },
	}.provider()
	tune := func(ctx context.Context, c Client, s State, old, props Object) error {
		in := Object{"KeyId": s.Ref}
		for _, field := range []string{"Enabled", "EnableKeyRotation"} {
			value, ok := props[field]
			if !ok || equal(old[field], value) && (field != "EnableKeyRotation" || equal(old["RotationPeriodInDays"], props["RotationPeriodInDays"])) {
				continue
			}
			op := "Enable"
			if value == false {
				op = "Disable"
			}
			if field == "Enabled" {
				op += "Key"
			} else {
				op += "KeyRotation"
			}
			if op == "EnableKeyRotation" && props["RotationPeriodInDays"] != nil {
				in["RotationPeriodInDays"] = props["RotationPeriodInDays"]
			}
			if _, err := c.Call(ctx, "kms", op, in); err != nil {
				return err
			}
		}
		return nil
	}
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, tune(ctx, c, s, nil, props)
	}
	p.ReplaceOn = strings.Fields("KeySpec KeyUsage Origin MultiRegion")
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		if !equal(old["Description"], props["Description"]) {
			if _, err := c.Call(ctx, "kms", "UpdateKeyDescription", Object{"KeyId": s.Ref, "Description": str(props, "Description")}); err != nil {
				return s, err
			}
		}
		if v, ok := props["KeyPolicy"]; ok && !equal(old["KeyPolicy"], v) {
			if _, err := c.Call(ctx, "kms", "PutKeyPolicy", Object{"KeyId": s.Ref, "PolicyName": "default", "Policy": jsonText(v)}); err != nil {
				return s, err
			}
		}
		return s, tune(ctx, c, s, old, props)
	}
	p.Delete = func(ctx context.Context, c Client, s State, p Object) error {
		in := Object{"KeyId": s.Ref}
		if days, ok := p["PendingWindowInDays"]; ok {
			in["PendingWindowInDays"] = days
		}
		_, err := c.Call(ctx, "kms", "ScheduleKeyDeletion", in)
		return err
	}
	return p
}

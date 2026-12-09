package sfn

import (
	"context"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"

	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

func (s *Service) registerMachines() {
	s.registerAtomic("CreateStateMachine", s.createMachine)
	s.registerStored("DescribeStateMachine", s.describeMachine)
	s.registerAtomic("UpdateStateMachine", s.updateMachine)
	s.registerAtomic("DeleteStateMachine", s.deleteMachine)
	s.registerStored("ListStateMachines", s.listMachines)
	s.registerOperation("ValidateStateMachineDefinition", func(_ context.Context, in document) (document, error) {
		_, diagnostics := asl.Parse(asl.String(in, "definition"))
		status := "OK"
		if len(diagnostics) > 0 {
			status = "FAIL"
		}
		limit := int(asl.Number(in["maxResults"]))
		if limit <= 0 {
			limit = 100
		}
		return document{"result": status, "diagnostics": diagnostics[:min(limit, len(diagnostics))], "truncated": len(diagnostics) > limit}, nil
	})
}

func (s *Service) createMachine(d store, in document) (document, error) {
	name := asl.String(in, "name")
	if err := checkName(name); err != nil {
		return nil, err
	}
	definition := asl.String(in, "definition")
	if _, err := parseDefinition(definition); err != nil {
		return nil, err
	}
	role := asl.String(in, "roleArn")
	if !validRole(role) {
		return nil, problem("InvalidArn", "Invalid Role Arn: '%s'", role)
	}
	kind := asl.String(in, "type")
	if kind == "" {
		kind = "STANDARD"
	}
	if kind != "STANDARD" && kind != "EXPRESS" {
		return nil, problem("ValidationException", "Invalid state machine type: %s", kind)
	}
	arn := d.arn("stateMachine:" + name)
	old, err := d.get("machine", arn)
	if err == nil {
		if old["definition"] == definition && old["type"] == kind && sameMachineConfiguration(old, in) {
			out := selectFields(old, "stateMachineArn", "creationDate")
			if version := old["_initialVersion"]; version != nil {
				out["stateMachineVersionArn"] = version
			}
			return out, nil
		}
		return nil, problem("StateMachineAlreadyExists", "State Machine Already Exists: '%s'", arn)
	}
	if !missing(err) {
		return nil, err
	}
	machine := document{
		"stateMachineArn": arn, "name": name, "definition": definition, "roleArn": role, "status": "ACTIVE",
		"type": kind, "creationDate": numberTime(s.now()), "revisionId": s.uuid(),
		"loggingConfiguration":    document{"level": "OFF", "includeExecutionData": false},
		"tracingConfiguration":    document{"enabled": false},
		"encryptionConfiguration": document{"type": "AWS_OWNED_KEY"},
	}
	updateFields(machine, in, "tags", "loggingConfiguration", "tracingConfiguration", "encryptionConfiguration")
	machine["_publishOnCreate"] = in["publish"] == true
	if description, ok := in["versionDescription"]; ok {
		machine["_versionDescription"] = description
	}
	if err := d.put("machine", arn, machine); err != nil {
		return nil, err
	}
	out := selectFields(machine, "stateMachineArn", "creationDate")
	if in["publish"] == true {
		version, err := s.publishVersion(d, document{"stateMachineArn": arn, "description": in["versionDescription"]})
		if err != nil {
			return nil, err
		}
		out["stateMachineVersionArn"] = version["stateMachineVersionArn"]
		current, err := d.get("machine", arn)
		if err != nil {
			return nil, err
		}
		current["_initialVersion"] = version["stateMachineVersionArn"]
		if err := d.put("machine", arn, current); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func sameMachineConfiguration(old, in document) bool {
	if old["_publishOnCreate"] != (in["publish"] == true) || jsonString(old["_versionDescription"]) != jsonString(in["versionDescription"]) {
		return false
	}
	for _, key := range []string{"loggingConfiguration", "tracingConfiguration", "encryptionConfiguration"} {
		if value, ok := in[key]; ok && jsonString(value) != jsonString(old[key]) {
			return false
		}
	}
	return true
}

func validRole(role string) bool {
	arn, err := awslocal.ParseARN(role)
	return err == nil && arn.Service == "iam" && awslocal.ValidAccount(arn.Account) && strings.HasPrefix(arn.Resource, "role/")
}

func machineKind(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) != 8 {
		return "machine"
	}
	qualifier := parts[7]
	if strings.Trim(qualifier, "0123456789") == "" {
		return "version"
	}
	return "alias"
}

func (s *Service) describeMachine(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	kind := machineKind(arn)
	machine, err := d.get(kind, arn)
	if err != nil {
		return nil, err
	}
	if kind == "alias" {
		routes := asl.Objects(machine["routingConfiguration"])
		if len(routes) == 0 {
			return nil, problem("StateMachineDoesNotExist", "State Machine Does Not Exist: '%s'", arn)
		}
		machine, err = d.get("version", asl.String(routes[0], "stateMachineVersionArn"))
		if err != nil {
			return nil, err
		}
	}
	delete(machine, "tags")
	delete(machine, "_version")
	delete(machine, "_baseArn")
	delete(machine, "_publishOnCreate")
	delete(machine, "_versionDescription")
	delete(machine, "_initialVersion")
	return machine, nil
}
func (s *Service) updateMachine(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	machine, err := d.get("machine", arn)
	if err != nil {
		return nil, err
	}
	if definition, ok := in["definition"].(string); ok {
		if _, err := parseDefinition(definition); err != nil {
			return nil, err
		}
	}
	if role, ok := in["roleArn"]; ok && !validRole(asl.String(in, "roleArn")) {
		return nil, problem("InvalidArn", "Invalid Role Arn: '%v'", role)
	}
	updateFields(machine, in, "definition", "roleArn", "loggingConfiguration", "tracingConfiguration", "encryptionConfiguration")
	machine["revisionId"] = s.uuid()
	if err := d.put("machine", arn, machine); err != nil {
		return nil, err
	}
	out := document{"updateDate": numberTime(s.now()), "revisionId": machine["revisionId"]}
	if in["publish"] == true {
		version, err := s.publishVersion(d, document{"stateMachineArn": arn, "description": in["versionDescription"]})
		if err != nil {
			return nil, err
		}
		out["stateMachineVersionArn"] = version["stateMachineVersionArn"]
	}
	return out, nil
}
func (s *Service) deleteMachine(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	for _, kind := range []string{"alias", "version"} {
		rows, err := d.list(kind)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row["_baseArn"] == arn {
				key := "stateMachineVersionArn"
				if kind == "alias" {
					key = "stateMachineAliasArn"
				}
				if err := d.delete(kind, asl.String(row, key)); err != nil {
					return nil, err
				}
			}
		}
	}
	return nil, d.delete("machine", arn)
}
func (s *Service) listMachines(d store, in document) (document, error) {
	rows, err := d.list("machine")
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		rows[i] = selectFields(row, "stateMachineArn", "creationDate", "type", "name")
	}
	return page(in, "stateMachines", rows)
}

func clone(in document) document { return maps.Clone(in) }

package sfn

import (
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/sfn/asl"
)

func (s *Service) registerVersions() {
	s.registerAtomic("PublishStateMachineVersion", s.publishVersion)
	s.registerStored("ListStateMachineVersions", s.listVersions)
	s.registerStored("DeleteStateMachineVersion", s.deleteVersion)
	s.registerStored("CreateStateMachineAlias", s.createAlias)
	s.registerStored("DescribeStateMachineAlias", s.describeAlias)
	s.registerStored("UpdateStateMachineAlias", s.updateAlias)
	s.registerStored("DeleteStateMachineAlias", func(d store, in document) (document, error) {
		return nil, d.delete("alias", asl.String(in, "stateMachineAliasArn"))
	})
	s.registerStored("ListStateMachineAliases", s.listAliases)
}
func (s *Service) publishVersion(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	machine, err := d.get("machine", arn)
	if err != nil {
		return nil, err
	}
	if revision := asl.String(in, "revisionId"); revision != "" && revision != machine["revisionId"] {
		return nil, problem("ConflictException", "The state machine revision ID does not match.")
	}
	rows, err := d.list("version")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row["_baseArn"] == arn && row["revisionId"] == machine["revisionId"] {
			return selectFields(row, "stateMachineVersionArn", "creationDate"), nil
		}
	}
	next := int(asl.Number(machine["_version"])) + 1
	versionArn := fmt.Sprintf("%s:%d", arn, next)
	version := clone(machine)
	delete(version, "tags")
	version["_baseArn"] = arn
	version["_version"] = next
	version["stateMachineArn"] = versionArn
	version["stateMachineVersionArn"] = versionArn
	version["creationDate"] = numberTime(s.now())
	if description, ok := in["description"].(string); ok {
		version["description"] = description
	}
	machine["_version"] = next
	if err := d.put("machine", arn, machine); err != nil {
		return nil, err
	}
	if err := d.put("version", versionArn, version); err != nil {
		return nil, err
	}
	return selectFields(version, "stateMachineVersionArn", "creationDate"), nil
}
func (s *Service) listVersions(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	if _, err := d.get("machine", arn); err != nil {
		return nil, err
	}
	rows, err := d.list("version")
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(row document) bool { return row["_baseArn"] != arn })
	slices.SortFunc(rows, func(a, b document) int { return int(asl.Number(b["_version"]) - asl.Number(a["_version"])) })
	for i, row := range rows {
		rows[i] = selectFields(row, "stateMachineVersionArn", "creationDate")
	}
	return page(in, "stateMachineVersions", rows)
}
func (s *Service) deleteVersion(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineVersionArn")
	aliases, err := d.list("alias")
	if err != nil {
		return nil, err
	}
	for _, alias := range aliases {
		for _, route := range asl.Objects(alias["routingConfiguration"]) {
			if route["stateMachineVersionArn"] == arn {
				return nil, problem("ConflictException", "The state machine version is referenced by an alias.")
			}
		}
	}
	return nil, d.delete("version", arn)
}
func aliasRoutes(d store, in document) (string, error) {
	routes := asl.Objects(in["routingConfiguration"])
	if len(routes) < 1 || len(routes) > 2 {
		return "", problem("ValidationException", "An alias must route to one or two versions.")
	}
	var base string
	var total float64
	seen := map[string]bool{}
	for _, route := range routes {
		arn := asl.String(route, "stateMachineVersionArn")
		version, err := d.get("version", arn)
		if err != nil {
			return "", err
		}
		parent := asl.String(version, "_baseArn")
		weight := asl.Number(route["weight"])
		if seen[arn] || (base != "" && parent != base) || weight < 0 || weight > 100 {
			return "", problem("ValidationException", "Invalid alias routing configuration.")
		}
		seen[arn] = true
		base = parent
		total += weight
	}
	if total != 100 {
		return "", problem("ValidationException", "Alias routing weights must sum to 100.")
	}
	return base, nil
}
func (s *Service) createAlias(d store, in document) (document, error) {
	name := asl.String(in, "name")
	if err := checkName(name); err != nil {
		return nil, err
	}
	if strings.Trim(name, "0123456789") == "" {
		return nil, problem("InvalidName", "Invalid Name: '%s'", name)
	}
	base, err := aliasRoutes(d, in)
	if err != nil {
		return nil, err
	}
	arn := base + ":" + name
	if old, err := d.get("alias", arn); err == nil {
		if jsonString(old["routingConfiguration"]) == jsonString(in["routingConfiguration"]) {
			return selectFields(old, "stateMachineAliasArn", "creationDate"), nil
		}
		return nil, problem("ConflictException", "State machine alias already exists: %s", arn)
	} else if !missing(err) {
		return nil, err
	}
	now := numberTime(s.now())
	alias := document{"stateMachineAliasArn": arn, "name": name, "_baseArn": base, "creationDate": now, "updateDate": now}
	updateFields(alias, in, "description", "routingConfiguration")
	return selectFields(alias, "stateMachineAliasArn", "creationDate"), d.put("alias", arn, alias)
}
func (s *Service) describeAlias(d store, in document) (document, error) {
	alias, err := d.get("alias", asl.String(in, "stateMachineAliasArn"))
	if err != nil {
		return nil, err
	}
	delete(alias, "_baseArn")
	return alias, nil
}
func (s *Service) updateAlias(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineAliasArn")
	alias, err := d.get("alias", arn)
	if err != nil {
		return nil, err
	}
	if _, ok := in["routingConfiguration"]; ok {
		base, err := aliasRoutes(d, in)
		if err != nil {
			return nil, err
		}
		if alias["_baseArn"] != base {
			return nil, problem("ValidationException", "Alias versions must belong to the same state machine.")
		}
	}
	updateFields(alias, in, "routingConfiguration", "description")
	alias["updateDate"] = numberTime(s.now())
	return document{"updateDate": alias["updateDate"]}, d.put("alias", arn, alias)
}
func (s *Service) listAliases(d store, in document) (document, error) {
	arn := asl.String(in, "stateMachineArn")
	if _, err := d.get("machine", arn); err != nil {
		return nil, err
	}
	rows, err := d.list("alias")
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(row document) bool { return row["_baseArn"] != arn })
	for i, row := range rows {
		rows[i] = selectFields(row, "stateMachineAliasArn", "creationDate")
	}
	return page(in, "stateMachineAliases", rows)
}

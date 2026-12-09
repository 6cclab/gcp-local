package ecs

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) registerDefinitions() {
	s.register("RegisterTaskDefinition", true, s.registerDefinition)
	s.register("DescribeTaskDefinition", false, describeDefinition)
	s.register("ListTaskDefinitions", false, listDefinitions)
	s.register("ListTaskDefinitionFamilies", false, listFamilies)
	s.register("DeregisterTaskDefinition", true, deregisterDefinition)
	s.register("DeleteTaskDefinitions", true, deleteDefinitions)
}

func definitionFor(state *regionState, ref string, active bool) (document, error) {
	name := resourceName(ref)
	var definition document
	if strings.Contains(name, ":") {
		definition = state.Definitions[name]
	} else if !strings.HasPrefix(ref, "arn:") {
		for _, candidate := range state.Definitions {
			if candidate.str("family") == name && candidate.str("status") == "ACTIVE" && candidate.num("revision") > definition.num("revision") {
				definition = candidate
			}
		}
	}
	if !matches(definition, "taskDefinitionArn", ref) || active && definition.str("status") != "ACTIVE" {
		return nil, clientError("Unable to describe task definition.")
	}
	return definition, nil
}

func (s *Service) registerDefinition(c protocol.Caller, state *regionState, in document) (document, error) {
	if err := validateRoles(c, in); err != nil {
		return nil, err
	}
	family := in.str("family")
	if !namePattern.MatchString(family) {
		return nil, clientError("Family contains invalid characters.")
	}
	defs := in.objects("containerDefinitions")
	if len(defs) == 0 {
		return nil, clientError("Container definitions cannot be empty.")
	}
	if err := validateContainers(defs, in.objects("volumes")); err != nil {
		return nil, err
	}
	revision := state.Revisions[family] + 1
	key := fmt.Sprintf("%s:%d", family, revision)
	definition := maps.Clone(in)
	definition["containerDefinitions"] = defs
	definition["taskDefinitionArn"] = arn(c, "task-definition/"+key)
	definition["revision"], definition["status"] = revision, "ACTIVE"
	definition["registeredAt"], definition["registeredBy"] = timestamp(s.now()), c.Arn
	if definition.str("networkMode") == "" {
		definition["networkMode"] = "bridge"
	}
	if slices.Contains(in.strings("requiresCompatibilities"), "FARGATE") && definition.str("networkMode") != "awsvpc" {
		return nil, clientError("Fargate requires task definition to have networkMode 'awsvpc'.")
	}
	for _, field := range []string{"volumes", "placementConstraints", "requiresAttributes", "compatibilities"} {
		if _, ok := definition[field]; !ok {
			definition[field] = []any{}
		}
	}
	compatible := []string{"EC2"}
	if definition.str("networkMode") == "awsvpc" {
		compatible = append(compatible, "FARGATE")
	}
	definition["compatibilities"] = compatible
	state.Definitions[key], state.Revisions[family] = definition, revision
	return definitionOutput(definition, true), nil
}

func validateContainers(defs, volumes []document) error {
	names, volumeNames := map[string]document{}, map[string]bool{}
	for _, volume := range volumes {
		if name := volume.str("name"); !namePattern.MatchString(name) || volumeNames[name] {
			return clientError("Volume names must be valid and unique.")
		} else {
			volumeNames[name] = true
		}
	}
	essential := false
	for _, def := range defs {
		name := def.str("name")
		if !namePattern.MatchString(name) || names[name] != nil || def.str("image") == "" {
			return clientError("Container definitions must have a unique name and an image.")
		}
		names[name] = def
		if _, ok := def["essential"]; !ok {
			def["essential"] = true
		}
		essential = essential || def.flag("essential")
		for _, mount := range def.objects("mountPoints") {
			if !volumeNames[mount.str("sourceVolume")] || !strings.HasPrefix(mount.str("containerPath"), "/") {
				return clientError("Mount point must name an existing volume and an absolute container path.")
			}
		}
		for _, port := range def.objects("portMappings") {
			if port.num("containerPort") < 1 || port.num("containerPort") > 65535 || port.num("hostPort") < 0 || port.num("hostPort") > 65535 {
				return clientError("Port mappings must specify valid ports.")
			}
			if port.str("protocol") == "" {
				port["protocol"] = "tcp"
			}
			if !slices.Contains([]string{"tcp", "udp"}, port.str("protocol")) {
				return clientError("Port mapping protocol must be tcp or udp.")
			}
		}
	}
	if !essential {
		return clientError("Task definition must have at least one essential container.")
	}
	visited, visiting := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if visiting[name] {
			return clientError("Container dependencies cannot form a cycle.")
		}
		if visited[name] {
			return nil
		}
		visiting[name] = true
		for _, dep := range names[name].objects("dependsOn") {
			target, condition := dep.str("containerName"), dep.str("condition")
			if names[target] == nil || !slices.Contains([]string{"START", "COMPLETE", "SUCCESS", "HEALTHY"}, condition) {
				return clientError("Invalid container dependency.")
			}
			if (condition == "COMPLETE" || condition == "SUCCESS") && names[target].flag("essential") {
				return clientError("COMPLETE and SUCCESS dependencies cannot target essential containers.")
			}
			if condition == "HEALTHY" && names[target].obj("healthCheck") == nil {
				return clientError("A HEALTHY dependency requires a health check.")
			}
			if err := visit(target); err != nil {
				return err
			}
		}
		delete(visiting, name)
		visited[name] = true
		return nil
	}
	for _, name := range sortedKeys(names) {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

func definitionOutput(def document, tags bool) document {
	view := maps.Clone(def)
	delete(view, "tags")
	out := document{"taskDefinition": view}
	if tags {
		out["tags"] = def.objects("tags")
	}
	return out
}

func describeDefinition(_ protocol.Caller, state *regionState, in document) (document, error) {
	def, err := definitionFor(state, in.str("taskDefinition"), false)
	if err != nil {
		return nil, err
	}
	return definitionOutput(def, slices.Contains(in.strings("include"), "TAGS")), nil
}

func deregisterDefinition(_ protocol.Caller, state *regionState, in document) (document, error) {
	ref := in.str("taskDefinition")
	if !strings.Contains(resourceName(ref), ":") {
		return nil, invalid("Task definition must include a revision.")
	}
	def, err := definitionFor(state, ref, false)
	if err != nil {
		return nil, err
	}
	if def.str("status") == "ACTIVE" {
		def["status"] = "INACTIVE"
	}
	return definitionOutput(def, false), nil
}

func deleteDefinitions(_ protocol.Caller, state *regionState, in document) (document, error) {
	refs := in.strings("taskDefinitions")
	if len(refs) < 1 || len(refs) > 10 {
		return nil, invalid("Specify between 1 and 10 task definitions.")
	}
	result, failures := []document{}, []document{}
	for _, ref := range refs {
		def, err := definitionFor(state, ref, false)
		switch {
		case err != nil:
			failures = append(failures, missing(ref))
		case def.str("status") == "ACTIVE":
			failures = append(failures, document{"arn": def.str("taskDefinitionArn"), "reason": "ACTIVE"})
		default:
			def["status"] = "DELETE_IN_PROGRESS"
			result = append(result, definitionOutput(def, false).obj("taskDefinition"))
		}
	}
	return document{"taskDefinitions": result, "failures": failures}, nil
}

func (s *Service) removeDefinitions(state *regionState) {
	inUse := map[string]bool{}
	for _, task := range state.Tasks {
		if task.Data.str("lastStatus") != "STOPPED" {
			inUse[task.Data.str("taskDefinitionArn")] = true
		}
	}
	for _, service := range state.Services {
		if service.Data.str("status") == "INACTIVE" {
			continue
		}
		for _, dep := range service.Deployments {
			inUse[dep.Data.str("taskDefinition")] = true
		}
	}
	for key, def := range state.Definitions {
		if def.str("status") == "DELETE_IN_PROGRESS" && !inUse[def.str("taskDefinitionArn")] {
			delete(state.Definitions, key)
		}
	}
}

func listDefinitions(_ protocol.Caller, state *regionState, in document) (document, error) {
	status := in.str("status")
	if status == "" {
		status = "ACTIVE"
	}
	if !slices.Contains([]string{"ACTIVE", "INACTIVE", "DELETE_IN_PROGRESS"}, status) {
		return nil, invalid("Invalid task definition status.")
	}
	defs := []document{}
	for _, def := range state.Definitions {
		if def.str("status") == status && strings.HasPrefix(def.str("family"), in.str("familyPrefix")) {
			defs = append(defs, def)
		}
	}
	slices.SortFunc(defs, func(a, b document) int {
		if byFamily := strings.Compare(a.str("family"), b.str("family")); byFamily != 0 {
			return byFamily
		}
		return a.num("revision") - b.num("revision")
	})
	if in.str("sort") == "DESC" {
		slices.Reverse(defs)
	}
	arns := []string{}
	for _, def := range defs {
		arns = append(arns, def.str("taskDefinitionArn"))
	}
	return paged(in, "taskDefinitionArns", arns)
}

func listFamilies(_ protocol.Caller, state *regionState, in document) (document, error) {
	status := in.str("status")
	if status == "" {
		status = "ACTIVE"
	}
	if !slices.Contains([]string{"ACTIVE", "INACTIVE", "ALL"}, status) {
		return nil, invalid("Invalid task definition family status.")
	}
	families := map[string]bool{}
	for _, def := range state.Definitions {
		family := def.str("family")
		if strings.HasPrefix(family, in.str("familyPrefix")) {
			families[family] = families[family] || def.str("status") == "ACTIVE"
		}
	}
	names := []string{}
	for _, family := range sortedKeys(families) {
		if status == "ALL" || families[family] == (status == "ACTIVE") {
			names = append(names, family)
		}
	}
	return paged(in, "families", names)
}

// Package template parses and evaluates CloudFormation templates.
package template

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type Object = map[string]any

type Template struct {
	Version     string
	Description string
	Parameters  map[string]Object
	Mappings    Object
	Conditions  Object
	Resources   map[string]Resource
	Outputs     map[string]Output
}

type Resource struct {
	Type                string
	Properties          Object
	Condition           string
	DependsOn           any
	DeletionPolicy      string
	UpdateReplacePolicy string
}

type Output struct {
	Description string
	Condition   string
	Value       any
	Export      Object
}

// readRoot parses the single YAML or JSON document in a template body.
func readRoot(body string) (*yaml.Node, error) {
	var root yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(body))
	if err := decoder.Decode(&root); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("template must contain one document")
	}
	if len(root.Content) != 1 {
		return nil, fmt.Errorf("template must be an object")
	}
	return &root, nil
}

func Parse(body string) (*Template, error) {
	root, err := readRoot(body)
	if err != nil {
		return nil, err
	}
	if root.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("template must be an object")
	}
	if err := normalize(root.Content[0], 0, false); err != nil {
		return nil, err
	}
	var raw map[string]yaml.Node
	if err := root.Content[0].Decode(&raw); err != nil {
		return nil, err
	}
	if _, ok := raw["Transform"]; ok {
		return nil, fmt.Errorf("aws-local doesn't run transforms")
	}
	var t Template
	sections := map[string]any{
		"AWSTemplateFormatVersion": &t.Version, "Description": &t.Description, "Parameters": &t.Parameters,
		"Mappings": &t.Mappings, "Conditions": &t.Conditions,
	}
	for name, target := range sections {
		if node, ok := raw[name]; ok {
			if err := node.Decode(target); err != nil {
				return nil, err
			}
		}
	}
	var resources map[string]struct {
		Type                string `yaml:"Type"`
		Properties          Object `yaml:"Properties"`
		Condition           string `yaml:"Condition"`
		DependsOn           any    `yaml:"DependsOn"`
		DeletionPolicy      string `yaml:"DeletionPolicy"`
		UpdateReplacePolicy string `yaml:"UpdateReplacePolicy"`
	}
	var outputs map[string]struct {
		Description string `yaml:"Description"`
		Condition   string `yaml:"Condition"`
		Value       any    `yaml:"Value"`
		Export      Object `yaml:"Export"`
	}
	if node, ok := raw["Resources"]; ok {
		if err := node.Decode(&resources); err != nil {
			return nil, err
		}
	}
	if node, ok := raw["Outputs"]; ok {
		if err := node.Decode(&outputs); err != nil {
			return nil, err
		}
	}
	if len(resources) == 0 {
		return nil, fmt.Errorf("Template format error: At least one Resources member must be defined")
	}
	t.Resources = make(map[string]Resource, len(resources))
	t.Outputs = make(map[string]Output, len(outputs))
	for id, r := range resources {
		if r.Type == "" {
			return nil, fmt.Errorf("resource %s requires Type", id)
		}
		t.Resources[id] = Resource(r)
	}
	for id, o := range outputs {
		t.Outputs[id] = Output(o)
	}
	_, err = t.Levels()
	return &t, err
}

var shortForms = strings.Fields("Ref GetAtt Sub Join Select Split If Equals And Or Not FindInMap Base64 Cidr GetAZs ImportValue Condition Length ToJsonString")

func normalize(n *yaml.Node, depth int, allowTransform bool) error {
	if depth > 128 {
		return fmt.Errorf("template nesting exceeds 128 levels")
	}
	// CloudFormation treats dates as strings.
	if n.Tag == "!!timestamp" {
		n.Tag = "!!str"
	}
	if n.Kind == yaml.AliasNode {
		return fmt.Errorf("YAML aliases are unsupported")
	}
	for _, child := range n.Content {
		if err := normalize(child, depth+1, allowTransform); err != nil {
			return err
		}
	}
	if strings.HasPrefix(n.Tag, "!") && !strings.HasPrefix(n.Tag, "!!") {
		name := strings.TrimPrefix(n.Tag, "!")
		if !slices.Contains(shortForms, name) {
			return fmt.Errorf("unsupported YAML tag %s", n.Tag)
		}
		arg := *n
		switch arg.Kind {
		case yaml.SequenceNode:
			arg.Tag = "!!seq"
		case yaml.MappingNode:
			arg.Tag = "!!map"
		default:
			arg.Tag = "!!str"
		}
		key := name
		if name != "Ref" && name != "Condition" {
			key = "Fn::" + name
		}
		*n = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &arg,
		}}
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("template keys must be scalars")
			}
			if key.Value == "Fn::Transform" && !allowTransform {
				return fmt.Errorf("aws-local doesn't run transforms")
			}
			key.Tag = "!!str"
		}
	}
	return nil
}

func Keys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

var substitutions = regexp.MustCompile(`\$\{([^}]+)\}`)

func getAtt(v any) (string, string, bool) {
	switch arg := v.(type) {
	case string:
		return strings.Cut(arg, ".")
	case []any:
		if len(arg) == 2 {
			return String(arg[0]), String(arg[1]), true
		}
	}
	return "", "", false
}

func references(v any, add func(string)) {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			references(item, add)
		}
	case Object:
		for key, arg := range v {
			switch key {
			case "Ref":
				add(String(arg))
			case "Fn::GetAtt":
				id, _, _ := getAtt(arg)
				add(id)
			case "Fn::Sub":
				pattern, overrides := subArgs(arg)
				for _, match := range substitutions.FindAllStringSubmatch(pattern, -1) {
					name := match[1]
					if _, exists := overrides[name]; !exists && !strings.HasPrefix(name, "!") {
						id, _, _ := strings.Cut(name, ".")
						add(id)
					}
				}
			}
			references(arg, add)
		}
	}
}

// Levels groups independent resources and sorts each group by logical ID.
func (t *Template) Levels() ([][]string, error) {
	pending := make(map[string]map[string]bool)
	for id, r := range t.Resources {
		deps := map[string]bool{}
		add := func(dep string) {
			if _, exists := t.Resources[dep]; exists {
				deps[dep] = true
			}
		}
		explicit := func(dep string) error {
			if _, ok := t.Resources[dep]; !ok {
				return fmt.Errorf("Template format error: Unresolved resource dependencies [%s] in the Resources block of the template", dep)
			}
			add(dep)
			return nil
		}
		switch d := r.DependsOn.(type) {
		case nil:
		case string:
			if err := explicit(d); err != nil {
				return nil, err
			}
		case []any:
			for _, dep := range d {
				if err := explicit(String(dep)); err != nil {
					return nil, err
				}
			}
		default:
			return nil, fmt.Errorf("invalid DependsOn for %s", id)
		}
		references(r.Properties, add)
		pending[id] = deps
	}
	var levels [][]string
	for len(pending) > 0 {
		var level []string
		for _, id := range Keys(pending) {
			if len(pending[id]) == 0 {
				level = append(level, id)
			}
		}
		if len(level) == 0 {
			return nil, fmt.Errorf("Circular dependency between resources: [%s]", strings.Join(Keys(pending), ", "))
		}
		levels = append(levels, level)
		for _, id := range level {
			delete(pending, id)
		}
		for _, deps := range pending {
			for _, id := range level {
				delete(deps, id)
			}
		}
	}
	return levels, nil
}

func (t *Template) Capabilities() []string {
	nameProperties := map[string]string{
		"AWS::IAM::Role": "RoleName", "AWS::IAM::User": "UserName",
		"AWS::IAM::Group": "GroupName", "AWS::IAM::ManagedPolicy": "ManagedPolicyName",
		"AWS::IAM::InstanceProfile": "InstanceProfileName",
	}
	var iam, named bool
	for _, r := range t.Resources {
		if strings.HasPrefix(r.Type, "AWS::IAM::") {
			iam = true
			if prop, ok := nameProperties[r.Type]; ok && r.Properties[prop] != nil {
				named = true
			}
		}
	}
	if named {
		return []string{"CAPABILITY_NAMED_IAM"}
	}
	if iam {
		return []string{"CAPABILITY_IAM"}
	}
	return nil
}

package template

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// TransformOptions supplies what the transforms need from the service.
type TransformOptions struct {
	// Fetch returns the body of an s3://bucket/key location (AWS::Include).
	Fetch func(location string) (string, error)
	// Values are the parameter values of the stack, by name. Fn::ForEach
	// collections and policy attributes can refer to them.
	Values map[string]string
	SSM    func(string) (string, error)
	Pseudo Object
	// Macro runs the Lambda-backed macro with that name over a fragment and
	// returns the fragment it answers with. Without it, only the built-in
	// transforms run.
	Macro func(name string, call MacroCall) (any, error)
}

// MacroCall is what a macro receives besides the fragment itself.
type MacroCall struct {
	Fragment any
	Params   Object
	// Values are the template's parameter values.
	Values Object
}

const (
	transformSAM     = "AWS::Serverless-2016-10-31"
	transformInclude = "AWS::Include"
	transformLangExt = "AWS::LanguageExtensions"
)

type transformSpec struct {
	name   string
	params Object
}

type transformer struct {
	doc  map[string]any
	opts TransformOptions
}

// Transform runs the template's transforms (SAM, AWS::Include and
// AWS::LanguageExtensions) and returns the processed template as JSON. It
// returns "" when the template has none, so callers keep the original.
func Transform(body string, opts TransformOptions) (string, error) {
	root, err := readRoot(body)
	if err != nil {
		return "", err
	}
	if root.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("template must be an object")
	}
	if err := normalize(root.Content[0], 0, true); err != nil {
		return "", err
	}
	var doc map[string]any
	if err := root.Content[0].Decode(&doc); err != nil {
		return "", err
	}
	if _, declared := doc["Transform"]; !declared && !hasIncludeMacro(doc) {
		return "", nil
	}
	specs, err := transformSpecs(doc["Transform"])
	if err != nil {
		return "", err
	}
	delete(doc, "Transform")
	t := &transformer{doc: doc, opts: opts}
	for _, spec := range specs {
		if !builtinTransform(spec.name) && opts.Macro == nil {
			return "", fmt.Errorf("Template format error: aws-local doesn't run the %s transform. It runs %s, %s and %s", spec.name, transformSAM, transformInclude, transformLangExt)
		}
	}
	for _, spec := range specs {
		if spec.name == transformInclude {
			snippet, err := t.snippet(spec.params)
			if err != nil {
				return "", err
			}
			included, ok := snippet.(map[string]any)
			if !ok {
				return "", fmt.Errorf("Template format error: the %s snippet must be an object", transformInclude)
			}
			for key, value := range included {
				if _, exists := doc[key]; !exists {
					doc[key] = value
				}
			}
		}
	}
	value, err := t.includes(doc, 0)
	if err != nil {
		return "", err
	}
	t.doc = value.(map[string]any)
	// The transforms run in the order the template lists them.
	for _, spec := range specs {
		var err error
		switch spec.name {
		case transformInclude:
		case transformLangExt:
			err = t.languageExtensions()
		case transformSAM:
			err = t.sam()
		default:
			err = t.macro(spec)
		}
		if err != nil {
			return "", err
		}
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(t.doc); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func builtinTransform(name string) bool {
	return name == transformInclude || name == transformSAM || name == transformLangExt
}

// macroParams evaluates the Parameters a template passes to a macro.
func (t *transformer) macroParams(spec transformSpec) (Object, error) {
	if spec.params == nil {
		return Object{}, nil
	}
	value, err := t.environment().Eval(spec.params)
	if err != nil {
		return nil, err
	}
	params, _ := value.(map[string]any)
	return params, nil
}

// macro runs a Lambda-backed macro over the whole template (the part outside
// the Transform section) and replaces the template with its answer.
func (t *transformer) macro(spec transformSpec) error {
	params, err := t.macroParams(spec)
	if err != nil {
		return err
	}
	fragment, err := t.opts.Macro(spec.name, MacroCall{Fragment: t.doc, Params: params, Values: t.environment().Parameters})
	if err != nil {
		return err
	}
	doc, ok := fragment.(map[string]any)
	if !ok {
		return fmt.Errorf("Transform %s returned a fragment that isn't an object.", spec.name)
	}
	t.doc = doc
	return nil
}

// fragmentMacro runs a macro named by Fn::Transform over the keys beside it
// and returns what the macro answers in place of the whole object.
func (t *transformer) fragmentMacro(spec transformSpec, object map[string]any, depth int) (any, error) {
	if t.opts.Macro == nil {
		return nil, fmt.Errorf("Template format error: aws-local doesn't run the %s macro here.", spec.name)
	}
	rest := map[string]any{}
	for key, value := range object {
		if key != "Fn::Transform" {
			rest[key] = value
		}
	}
	// The macros nested deepest run first.
	inner, err := t.includes(rest, depth+1)
	if err != nil {
		return nil, err
	}
	params, err := t.macroParams(spec)
	if err != nil {
		return nil, err
	}
	return t.opts.Macro(spec.name, MacroCall{Fragment: inner, Params: params, Values: t.environment().Parameters})
}

func hasIncludeMacro(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["Fn::Transform"]; ok {
			return true
		}
		for _, child := range v {
			if hasIncludeMacro(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasIncludeMacro)
	}
	return false
}

func transformSpecs(v any) ([]transformSpec, error) {
	one := func(v any) (transformSpec, error) {
		switch v := v.(type) {
		case string:
			return transformSpec{name: v}, nil
		case map[string]any:
			params, _ := v["Parameters"].(map[string]any)
			return transformSpec{name: String(v["Name"]), params: params}, nil
		}
		return transformSpec{}, fmt.Errorf("Template format error: Transform must be a name or a list of names")
	}
	switch v := v.(type) {
	case nil:
		return nil, nil
	case []any:
		var specs []transformSpec
		for _, item := range v {
			spec, err := one(item)
			if err != nil {
				return nil, err
			}
			specs = append(specs, spec)
		}
		return specs, nil
	}
	spec, err := one(v)
	return []transformSpec{spec}, err
}

// environment evaluates intrinsics that only need the template's parameters,
// mappings and conditions, as the transforms run before any resource exists.
func (t *transformer) environment() Environment {
	partial := &Template{}
	for name, target := range map[string]any{"Parameters": &partial.Parameters, "Mappings": &partial.Mappings, "Conditions": &partial.Conditions} {
		if section, ok := t.doc[name]; ok {
			data, err := json.Marshal(section)
			if err == nil {
				_ = json.Unmarshal(data, target)
			}
		}
	}
	params, _, err := partial.Bind(t.opts.Values, t.opts.SSM)
	if err != nil {
		// A parameter without a value only matters if a transform reads it.
		params = Object{}
	}
	pseudo := Object{"AWS::Partition": "aws", "AWS::URLSuffix": "amazonaws.com"}
	for key, value := range t.opts.Pseudo {
		pseudo[key] = value
	}
	return Environment{Template: partial, Parameters: params, Pseudo: pseudo}
}

// snippet fetches the object an AWS::Include Location points to.
func (t *transformer) snippet(params map[string]any) (any, error) {
	location, err := t.environment().Eval(params["Location"])
	if err != nil {
		return nil, err
	}
	uri, ok := location.(string)
	if !ok || !strings.HasPrefix(uri, "s3://") {
		return nil, fmt.Errorf("Template format error: %s needs a Location of the form s3://bucket/key", transformInclude)
	}
	if t.opts.Fetch == nil {
		return nil, fmt.Errorf("Template format error: %s can't read %s here", transformInclude, uri)
	}
	body, err := t.opts.Fetch(uri)
	if err != nil {
		return nil, fmt.Errorf("Template format error: couldn't read %s: %w", uri, err)
	}
	root, err := readRoot(body)
	if err != nil {
		return nil, fmt.Errorf("Template format error: %s isn't valid JSON or YAML: %w", uri, err)
	}
	if err := normalize(root.Content[0], 0, true); err != nil {
		return nil, err
	}
	var value any
	if err := root.Content[0].Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// includes replaces every Fn::Transform of AWS::Include with its snippet.
func (t *transformer) includes(v any, depth int) (any, error) {
	if depth > 16 {
		return nil, fmt.Errorf("Template format error: AWS::Include snippets nest more than 16 levels deep")
	}
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			value, err := t.includes(item, depth)
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	case map[string]any:
		if call, ok := v["Fn::Transform"]; ok {
			specs, err := transformSpecs(call)
			if err != nil || len(specs) != 1 {
				return nil, fmt.Errorf("Template format error: Fn::Transform needs a Name and Parameters")
			}
			if specs[0].name != transformInclude {
				return t.fragmentMacro(specs[0], v, depth)
			}
			snippet, err := t.snippet(specs[0].params)
			if err != nil {
				return nil, err
			}
			rest := map[string]any{}
			for key, value := range v {
				if key != "Fn::Transform" {
					rest[key] = value
				}
			}
			if included, ok := snippet.(map[string]any); ok {
				for key, value := range included {
					if _, exists := rest[key]; !exists {
						rest[key] = value
					}
				}
				return t.includes(rest, depth+1)
			}
			if len(rest) > 0 {
				return nil, fmt.Errorf("Template format error: an Fn::Transform that returns a list or a string can't have other keys beside it")
			}
			return t.includes(snippet, depth+1)
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			value, err := t.includes(item, depth)
			if err != nil {
				return nil, err
			}
			out[key] = value
		}
		return out, nil
	}
	return v, nil
}

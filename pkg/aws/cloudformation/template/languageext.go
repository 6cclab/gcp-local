package template

import (
	"fmt"
	"regexp"
	"strings"
)

const forEachPrefix = "Fn::ForEach::"

// languageExtensions expands Fn::ForEach and evaluates intrinsic functions
// in DeletionPolicy and UpdateReplacePolicy. Fn::Length, Fn::ToJsonString
// and Fn::FindInMap with DefaultValue are evaluated with the other
// intrinsics, after the transform.
func (t *transformer) languageExtensions() error {
	env := t.environment()
	for _, section := range []string{"Resources", "Conditions", "Outputs"} {
		value, ok := t.doc[section]
		if !ok {
			continue
		}
		expanded, err := t.forEach(env, value)
		if err != nil {
			return err
		}
		t.doc[section] = expanded
	}
	resources, _ := t.doc["Resources"].(map[string]any)
	for id, item := range resources {
		resource, _ := item.(map[string]any)
		for _, attribute := range []string{"DeletionPolicy", "UpdateReplacePolicy"} {
			policy, ok := resource[attribute]
			if !ok {
				continue
			}
			if _, isString := policy.(string); isString {
				continue
			}
			value, err := env.Eval(policy)
			if err != nil {
				return fmt.Errorf("Template format error: %s of %s: %w", attribute, id, err)
			}
			resource[attribute] = String(value)
		}
	}
	return nil
}

func (t *transformer) forEach(env Environment, v any) (any, error) {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			value, err := t.forEach(env, item)
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for _, key := range Keys(v) {
			if !strings.HasPrefix(key, forEachPrefix) {
				value, err := t.forEach(env, v[key])
				if err != nil {
					return nil, err
				}
				if _, exists := out[key]; exists {
					return nil, fmt.Errorf("Template format error: %s is defined twice", key)
				}
				out[key] = value
				continue
			}
			loop := strings.TrimPrefix(key, forEachPrefix)
			args, ok := v[key].([]any)
			if loop == "" || !ok || len(args) != 3 {
				return nil, fmt.Errorf("Template format error: %s needs an identifier, a collection and an output template", key)
			}
			identifier, ok := args[0].(string)
			body, bodyOK := args[2].(map[string]any)
			if !ok || identifier == "" || !bodyOK {
				return nil, fmt.Errorf("Template format error: %s needs an identifier and an output template", key)
			}
			collection, err := env.Eval(args[1])
			if err != nil {
				return nil, fmt.Errorf("Template format error: the collection of %s: %w", key, err)
			}
			items, ok := collection.([]any)
			if !ok {
				return nil, fmt.Errorf("Template format error: the collection of %s must be a list", key)
			}
			for _, item := range items {
				produced, err := t.forEach(env, substituteLoop(body, identifier, String(item)))
				if err != nil {
					return nil, err
				}
				for outputKey, value := range produced.(map[string]any) {
					if _, exists := out[outputKey]; exists {
						return nil, fmt.Errorf("Template format error: %s produces %s more than once", key, outputKey)
					}
					out[outputKey] = value
				}
			}
		}
		return out, nil
	}
	return v, nil
}

var nonAlphanumeric = regexp.MustCompile(`[^A-Za-z0-9]`)

// substituteLoop replaces the loop identifier by the item: Ref, ${id} and
// &{id}, which keeps only letters and digits for use in logical IDs.
func substituteLoop(v any, identifier, item string) any {
	switch v := v.(type) {
	case string:
		v = strings.ReplaceAll(v, "${"+identifier+"}", item)
		return strings.ReplaceAll(v, "&{"+identifier+"}", nonAlphanumeric.ReplaceAllString(item, ""))
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = substituteLoop(child, identifier, item)
		}
		return out
	case map[string]any:
		if ref, ok := v["Ref"].(string); ok && len(v) == 1 && ref == identifier {
			return item
		}
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[substituteLoop(key, identifier, item).(string)] = substituteLoop(child, identifier, item)
		}
		return out
	}
	return v
}

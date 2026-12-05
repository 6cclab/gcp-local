package template

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

func String(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func (t *Template) Bind(values map[string]string, ssm func(string) (string, error)) (Object, map[string]string, error) {
	bound, raw := Object{}, map[string]string{}
	for _, key := range Keys(values) {
		if _, ok := t.Parameters[key]; !ok {
			return nil, nil, fmt.Errorf("Parameters: [%s] do not exist in the template", key)
		}
	}
	for _, key := range Keys(t.Parameters) {
		p := t.Parameters[key]
		value, ok := values[key]
		if !ok {
			defaultValue, exists := p["Default"]
			if !exists {
				return nil, nil, fmt.Errorf("Parameters: [%s] must have values", key)
			}
			value = ParameterString(defaultValue)
		}
		raw[key] = value
		kind := String(p["Type"])
		if inner, isSSM := strings.CutPrefix(kind, "AWS::SSM::Parameter::Value<"); isSSM && strings.HasSuffix(inner, ">") {
			if ssm == nil {
				return nil, nil, fmt.Errorf("no SSM parameter resolver")
			}
			var err error
			value, err = ssm(value)
			if err != nil {
				return nil, nil, err
			}
			kind = strings.TrimSuffix(inner, ">")
		}
		list := kind == "CommaDelimitedList" || strings.HasPrefix(kind, "List<")
		number := kind == "Number" || kind == "List<Number>"
		if !number && !list && kind != "String" && !strings.HasPrefix(kind, "AWS::EC2::") && kind != "AWS::SSM::Parameter::Name" {
			return nil, nil, fmt.Errorf("invalid parameter type %s", kind)
		}
		items := []string{value}
		if list {
			items = strings.Split(value, ",")
		}
		parsed := make([]any, len(items))
		for i, item := range items {
			if list {
				item = strings.TrimSpace(item)
			}
			if err := validateValue(p, item, number); err != nil {
				if reason := String(p["ConstraintDescription"]); reason != "" {
					err = fmt.Errorf("%s", reason)
				}
				return nil, nil, fmt.Errorf("Parameter %s failed to satisfy constraint: %w", key, err)
			}
			parsed[i] = item
		}
		if list {
			bound[key] = parsed
		} else {
			bound[key] = parsed[0]
		}
	}
	return bound, raw, nil
}

// ParameterString returns a parameter value in the form used by awsQuery.
func ParameterString(value any) string {
	list, ok := value.([]any)
	if !ok {
		return String(value)
	}
	items := make([]string, len(list))
	for i, item := range list {
		items[i] = String(item)
	}
	return strings.Join(items, ",")
}

func validateValue(p Object, value string, number bool) error {
	if allowed, exists := p["AllowedValues"]; exists {
		items, _ := allowed.([]any)
		found := false
		for _, item := range items {
			found = found || String(item) == value
		}
		if !found {
			return fmt.Errorf("must be one of the allowed values")
		}
	}
	if pattern, exists := p["AllowedPattern"]; exists {
		matched, err := regexp.MatchString("^(?:"+String(pattern)+")$", value)
		if err != nil {
			return err
		}
		if !matched {
			return fmt.Errorf("must match pattern %s", pattern)
		}
	}
	n := float64(utf8.RuneCountInString(value))
	min, max := "MinLength", "MaxLength"
	if number {
		var err error
		n, err = strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("must be a number")
		}
		min, max = "MinValue", "MaxValue"
	}
	for _, key := range []string{min, max} {
		if limit, exists := p[key]; exists {
			v, err := strconv.ParseFloat(String(limit), 64)
			if err != nil {
				return err
			}
			if key == min && n < v || key == max && n > v {
				return fmt.Errorf("%s is %s", key, limit)
			}
		}
	}
	return nil
}

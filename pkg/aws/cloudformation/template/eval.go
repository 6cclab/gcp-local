package template

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
)

type noValue struct{}

// IsNoValue reports whether evaluation returned the AWS::NoValue sentinel.
func IsNoValue(v any) bool {
	_, ok := v.(noValue)
	return ok
}

type Value struct {
	Ref        string
	Attributes Object
}

// Environment supplies the resolved inputs and service-backed lookups.
type Environment struct {
	Template          *Template
	Parameters        Object
	Pseudo            Object
	Resources         map[string]Value
	Import            func(string) (string, error)
	Dynamic           func(string, string) (string, error)
	AvailabilityZones func(string) []string
	conditions        map[string]bool
}

func (e Environment) Condition(name string) (bool, error) {
	if name == "" {
		return true, nil
	}
	if e.conditions[name] {
		return false, fmt.Errorf("circular condition %s", name)
	}
	v, ok := e.Template.Conditions[name]
	if !ok {
		return false, fmt.Errorf("undefined condition %s", name)
	}
	if e.conditions == nil {
		e.conditions = map[string]bool{}
	}
	e.conditions[name] = true
	defer delete(e.conditions, name)
	result, err := e.Eval(v)
	if err != nil {
		return false, err
	}
	b, ok := result.(bool)
	if !ok {
		return false, fmt.Errorf("condition %s must be a boolean", name)
	}
	return b, nil
}

func (e Environment) Eval(v any) (any, error) {
	switch v := v.(type) {
	case Object:
		if len(v) == 1 {
			for name, arg := range v {
				if name == "Ref" || name == "Condition" || strings.HasPrefix(name, "Fn::") {
					return e.intrinsic(name, arg)
				}
			}
		}
		out := Object{}
		for _, key := range Keys(v) {
			value, err := e.Eval(v[key])
			if err != nil {
				return nil, err
			}
			if _, omit := value.(noValue); !omit {
				out[key] = value
			}
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			value, err := e.Eval(item)
			if err != nil {
				return nil, err
			}
			if _, omit := value.(noValue); !omit {
				out = append(out, value)
			}
		}
		return out, nil
	case string:
		return e.resolveDynamic(v)
	default:
		return v, nil
	}
}

func (e Environment) ref(name string) (any, error) {
	if name == "AWS::NoValue" {
		return noValue{}, nil
	}
	if v, ok := e.Pseudo[name]; ok {
		return v, nil
	}
	if v, ok := e.Parameters[name]; ok {
		return v, nil
	}
	if v, ok := e.Resources[name]; ok {
		return v.Ref, nil
	}
	return nil, fmt.Errorf("unresolved reference %s", name)
}

func (e Environment) attribute(id, name string) (any, error) {
	if value, ok := e.Resources[id].Attributes[name]; ok {
		return value, nil
	}
	return nil, fmt.Errorf("resource %s does not have attribute %s", id, name)
}

func subArgs(v any) (string, Object) {
	if a, ok := v.([]any); ok && len(a) == 2 {
		overrides, _ := a[1].(Object)
		return String(a[0]), overrides
	}
	pattern, _ := v.(string)
	return pattern, nil
}

func (e Environment) interpolate(arg any) (string, error) {
	pattern, overrides := subArgs(arg)
	var failure error
	out := substitutions.ReplaceAllStringFunc(pattern, func(match string) string {
		name := match[2 : len(match)-1]
		if raw, literal := strings.CutPrefix(name, "!"); literal {
			return "${" + raw + "}"
		}
		if failure != nil {
			return ""
		}
		var result any
		if value, ok := overrides[name]; ok {
			result, failure = e.Eval(value)
		} else if id, att, ok := strings.Cut(name, "."); ok {
			result, failure = e.attribute(id, att)
		} else {
			result, failure = e.ref(name)
		}
		return String(result)
	})
	if failure != nil {
		return "", failure
	}
	return e.resolveDynamic(out)
}

func (e Environment) resolveDynamic(v string) (string, error) {
	var out strings.Builder
	for {
		before, rest, found := strings.Cut(v, "{{resolve:")
		out.WriteString(before)
		if !found {
			return out.String(), nil
		}
		payload, after, closed := strings.Cut(rest, "}}")
		kind, key, valid := strings.Cut(payload, ":")
		if !closed || !valid || key == "" || e.Dynamic == nil {
			return "", fmt.Errorf("invalid or unsupported dynamic reference")
		}
		resolved, err := e.Dynamic(kind, key)
		if err != nil {
			return "", err
		}
		out.WriteString(resolved)
		v = after
	}
}

func (e Environment) intrinsic(name string, arg any) (any, error) {
	invalid := func() (any, error) { return nil, fmt.Errorf("invalid arguments for %s", name) }
	switch name {
	case "Ref":
		return e.ref(String(arg))
	case "Condition":
		return e.Condition(String(arg))
	case "Fn::GetAtt":
		id, att, ok := getAtt(arg)
		if !ok {
			return invalid()
		}
		return e.attribute(id, att)
	case "Fn::Sub":
		switch a := arg.(type) {
		case string:
		case []any:
			if len(a) != 2 {
				return invalid()
			}
			if _, ok := a[0].(string); !ok {
				return invalid()
			}
			if _, ok := a[1].(Object); !ok {
				return invalid()
			}
		default:
			return invalid()
		}
		return e.interpolate(arg)
	case "Fn::If":
		items, ok := arg.([]any)
		if !ok || len(items) != 3 {
			return invalid()
		}
		b, err := e.Condition(String(items[0]))
		if err != nil {
			return nil, err
		}
		if b {
			return e.Eval(items[1])
		}
		return e.Eval(items[2])
	}
	value, err := e.Eval(arg)
	if err != nil {
		return nil, err
	}
	a, _ := value.([]any)
	switch name {
	case "Fn::Join":
		if len(a) != 2 {
			return invalid()
		}
		items, ok := a[1].([]any)
		if !ok {
			return invalid()
		}
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = String(item)
		}
		return strings.Join(parts, String(a[0])), nil
	case "Fn::Select":
		if len(a) != 2 {
			return invalid()
		}
		i, err := strconv.Atoi(String(a[0]))
		items, ok := a[1].([]any)
		if err != nil || !ok || i < 0 || i >= len(items) {
			return invalid()
		}
		return items[i], nil
	case "Fn::Split":
		if len(a) != 2 || String(a[0]) == "" {
			return invalid()
		}
		return listStrings(strings.Split(String(a[1]), String(a[0]))), nil
	case "Fn::Equals":
		if len(a) != 2 {
			return invalid()
		}
		return reflect.DeepEqual(a[0], a[1]) || String(a[0]) == String(a[1]), nil
	case "Fn::Not", "Fn::And", "Fn::Or":
		if name == "Fn::Not" && len(a) != 1 || name != "Fn::Not" && (len(a) < 2 || len(a) > 10) {
			return invalid()
		}
		result := name == "Fn::And"
		for _, v := range a {
			b, ok := v.(bool)
			if !ok {
				return invalid()
			}
			switch name {
			case "Fn::Not":
				return !b, nil
			case "Fn::And":
				result = result && b
			case "Fn::Or":
				result = result || b
			}
		}
		return result, nil
	case "Fn::FindInMap":
		if len(a) != 3 && len(a) != 4 {
			return invalid()
		}
		m, _ := e.Template.Mappings[String(a[0])].(Object)
		row, _ := m[String(a[1])].(Object)
		if result, exists := row[String(a[2])]; exists {
			return result, nil
		}
		if len(a) == 4 {
			// AWS::LanguageExtensions: a fourth argument supplies DefaultValue.
			if options, ok := a[3].(Object); ok {
				if fallback, ok := options["DefaultValue"]; ok {
					return fallback, nil
				}
			}
			return invalid()
		}
		return nil, fmt.Errorf("mapping %s::%s::%s not found", a[0], a[1], a[2])
	case "Fn::Length":
		if _, ok := value.([]any); !ok {
			return invalid()
		}
		return len(a), nil
	case "Fn::ToJsonString":
		switch value.(type) {
		case Object, []any:
		default:
			return invalid()
		}
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(value); err != nil {
			return nil, err
		}
		return strings.TrimSuffix(buf.String(), "\n"), nil
	case "Fn::Base64":
		return base64.StdEncoding.EncodeToString([]byte(String(value))), nil
	case "Fn::Cidr":
		if len(a) != 3 {
			return invalid()
		}
		return cidrs(String(a[0]), String(a[1]), String(a[2]))
	case "Fn::GetAZs":
		region := String(value)
		if region == "" {
			region = String(e.Pseudo["AWS::Region"])
		}
		if e.AvailabilityZones != nil {
			return listStrings(e.AvailabilityZones(region)), nil
		}
		return []any{region + "a", region + "b", region + "c"}, nil
	case "Fn::ImportValue":
		if e.Import == nil {
			return invalid()
		}
		return e.Import(String(value))
	default:
		return nil, fmt.Errorf("unsupported intrinsic %s", name)
	}
}

func listStrings(items []string) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func cidrs(block, countArg, hostBitsArg string) ([]any, error) {
	prefix, err := netip.ParsePrefix(block)
	count, countErr := strconv.Atoi(countArg)
	hostBits, bitsErr := strconv.Atoi(hostBitsArg)
	bits := prefix.Addr().BitLen()
	if err != nil || countErr != nil || bitsErr != nil || count < 1 || count > 256 || hostBits < 0 || hostBits > bits-prefix.Bits() {
		return nil, fmt.Errorf("invalid arguments for Fn::Cidr")
	}
	size := big.NewInt(1)
	size.Lsh(size, uint(hostBits))
	max := new(big.Int).Lsh(big.NewInt(1), uint(bits-prefix.Bits()-hostBits))
	if max.Cmp(big.NewInt(int64(count))) < 0 {
		return nil, fmt.Errorf("Fn::Cidr subnets exceed the address range")
	}
	addr := new(big.Int).SetBytes(prefix.Masked().Addr().AsSlice())
	out := make([]any, count)
	for i := range out {
		ip, _ := netip.AddrFromSlice(addr.FillBytes(make([]byte, bits/8)))
		out[i] = netip.PrefixFrom(ip, bits-hostBits).String()
		addr.Add(addr, size)
	}
	return out, nil
}

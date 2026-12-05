package sns

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Attribute is a message attribute as filter policies see it: its data type
// (String, String.Array, Number, Binary, with any custom suffix) and value
// as sent.
type Attribute struct {
	Type  string
	Value string
}

// Filter policy scopes.
const (
	ScopeAttributes = "MessageAttributes"
	ScopeBody       = "MessageBody"
)

// A policy is a JSON object. Its keys are all required (AND); "$or" holds
// alternative sub-policies. A key's value is an array of conditions, any of
// which may match (OR), or with the MessageBody scope a nested object that
// applies to the nested field. A condition is a literal (string, number,
// true, false, null: exact match) or an object with one operator: prefix,
// suffix, equals-ignore-case, anything-but, numeric, exists or cidr.

// ValidateFilterPolicy checks a policy the way Subscribe and
// SetSubscriptionAttributes do.
func ValidateFilterPolicy(policy, scope string) error {
	var p map[string]any
	if err := json.Unmarshal([]byte(policy), &p); err != nil {
		return fmt.Errorf("FilterPolicy: failed to parse JSON. %v", err)
	}
	return validateObject(p, scope == ScopeBody, 0)
}

func validateObject(p map[string]any, nested bool, depth int) error {
	if depth > 5 {
		return fmt.Errorf("FilterPolicy: Filter policy is too complex")
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := p[k]
		if k == "$or" {
			alts, ok := v.([]any)
			if !ok || len(alts) == 0 {
				return fmt.Errorf("FilterPolicy: $or must be an array of filter policies")
			}
			for _, a := range alts {
				obj, ok := a.(map[string]any)
				if !ok {
					return fmt.Errorf("FilterPolicy: $or must be an array of filter policies")
				}
				if err := validateObject(obj, nested, depth+1); err != nil {
					return err
				}
			}
			continue
		}
		switch v := v.(type) {
		case map[string]any:
			if !nested {
				return fmt.Errorf("FilterPolicy: Filter policy scope MessageAttributes does not support nested filter policy")
			}
			if err := validateObject(v, nested, depth+1); err != nil {
				return err
			}
		case []any:
			if len(v) == 0 {
				return fmt.Errorf("FilterPolicy: Attribute %s: Match value must be String, number, true, false, or null", k)
			}
			for _, c := range v {
				if err := validateCondition(c); err != nil {
					return fmt.Errorf("FilterPolicy: Attribute %s: %v", k, err)
				}
			}
		default:
			return fmt.Errorf("FilterPolicy: %s must be an object or an array", k)
		}
	}
	return nil
}

func validateCondition(c any) error {
	switch c := c.(type) {
	case string, float64, bool, nil:
		return nil
	case map[string]any:
		if len(c) != 1 {
			return fmt.Errorf("Only one operator per match is allowed")
		}
		for op, arg := range c {
			switch op {
			case "prefix", "suffix", "equals-ignore-case":
				if _, ok := arg.(string); !ok {
					return fmt.Errorf("%s match value must be String", op)
				}
			case "exists":
				if _, ok := arg.(bool); !ok {
					return fmt.Errorf("exists match pattern must be either true or false")
				}
			case "cidr":
				s, ok := arg.(string)
				if !ok {
					return fmt.Errorf("cidr match value must be String")
				}
				if _, err := netip.ParsePrefix(s); err != nil {
					if _, err := netip.ParseAddr(s); err != nil {
						return fmt.Errorf("Malformed CIDR, one '/' required")
					}
				}
			case "numeric":
				return validateNumeric(arg)
			case "anything-but":
				return validateAnythingBut(arg)
			default:
				return fmt.Errorf("Unrecognized match type %s", op)
			}
		}
		return nil
	}
	return fmt.Errorf("Match value must be String, number, true, false, or null")
}

func validateNumeric(arg any) error {
	list, ok := arg.([]any)
	if !ok || len(list) == 0 || len(list)%2 != 0 || len(list) > 4 {
		return fmt.Errorf("Invalid member in numeric match: the numeric match needs an operator and a number, or a range of two")
	}
	for i := 0; i < len(list); i += 2 {
		op, ok := list[i].(string)
		if !ok || !slices.Contains([]string{"=", "<", "<=", ">", ">="}, op) {
			return fmt.Errorf("Unrecognized numeric range operator: %v", list[i])
		}
		if _, ok := list[i+1].(float64); !ok {
			return fmt.Errorf("Value of %s must be numeric", op)
		}
	}
	if len(list) == 4 {
		lo, hi := list[0].(string), list[2].(string)
		if (lo != ">" && lo != ">=") || (hi != "<" && hi != "<=") {
			return fmt.Errorf("Bad numeric range operator: a range needs a lower bound (> or >=) then an upper bound (< or <=)")
		}
		if list[1].(float64) > list[3].(float64) {
			return fmt.Errorf("Bottom must be less than top")
		}
	}
	return nil
}

func validateAnythingBut(arg any) error {
	switch a := arg.(type) {
	case string, float64:
		return nil
	case []any:
		if len(a) == 0 {
			return fmt.Errorf("Match value must be String, number, true, false, or null")
		}
		for _, e := range a {
			switch e.(type) {
			case string, float64:
			default:
				return fmt.Errorf("Inside anything-but list, start|null|boolean is not supported")
			}
		}
		return nil
	case map[string]any:
		if len(a) != 1 {
			return fmt.Errorf("Only one operator per match is allowed")
		}
		for op, v := range a {
			if _, ok := v.(string); (op != "prefix" && op != "suffix") || !ok {
				return fmt.Errorf("Unsupported anything-but pattern: %s", op)
			}
		}
		return nil
	}
	return fmt.Errorf("anything-but must be a string, a number, a list of them, or a prefix or suffix")
}

// MatchFilterPolicy reports whether a message passes a subscription's filter
// policy. An empty policy passes everything. With the MessageBody scope the
// body is parsed as JSON; one that isn't an object fails any non-empty
// policy. The policy should already have passed ValidateFilterPolicy.
func MatchFilterPolicy(policy, scope string, attrs map[string]Attribute, body string) (bool, error) {
	if strings.TrimSpace(policy) == "" {
		return true, nil
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(policy), &p); err != nil {
		return false, fmt.Errorf("FilterPolicy: failed to parse JSON. %v", err)
	}
	if scope == ScopeBody {
		var data any
		if err := json.Unmarshal([]byte(body), &data); err != nil {
			return len(p) == 0, nil
		}
		return matchBody(p, data), nil
	}
	return matchAttributes(p, attrs), nil
}

// value is one value a condition is tried against.
type value struct {
	kind byte // 's' string, 'n' number, 'b' bool, 'z' null
	s    string
	n    float64
	b    bool
}

func fromJSON(v any) (value, bool) {
	switch v := v.(type) {
	case string:
		return value{kind: 's', s: v}, true
	case float64:
		return value{kind: 'n', n: v}, true
	case bool:
		return value{kind: 'b', b: v}, true
	case nil:
		return value{kind: 'z'}, true
	}
	return value{}, false
}

func attributeValues(a Attribute) []value {
	switch base, _, _ := strings.Cut(a.Type, "."); {
	case a.Type == "String.Array":
		var list []any
		if json.Unmarshal([]byte(a.Value), &list) != nil {
			return nil
		}
		var out []value
		for _, e := range list {
			if v, ok := fromJSON(e); ok {
				out = append(out, v)
			}
		}
		return out
	case base == "Number":
		if f, err := strconv.ParseFloat(a.Value, 64); err == nil {
			return []value{{kind: 'n', n: f}}
		}
		return nil
	case base == "String":
		return []value{{kind: 's', s: a.Value}}
	}
	return nil // binary values can't be matched, only tested for existing
}

func matchAttributes(p map[string]any, attrs map[string]Attribute) bool {
	for k, pv := range p {
		if k == "$or" {
			if !anyOf(pv, func(sub map[string]any) bool { return matchAttributes(sub, attrs) }) {
				return false
			}
			continue
		}
		conds, _ := pv.([]any)
		a, exists := attrs[k]
		if !matchLeaf(conds, attributeValues(a), exists) {
			return false
		}
	}
	return true
}

func anyOf(v any, f func(map[string]any) bool) bool {
	alts, _ := v.([]any)
	for _, a := range alts {
		if obj, ok := a.(map[string]any); ok && f(obj) {
			return true
		}
	}
	return false
}

func matchBody(p map[string]any, data any) bool {
	obj, _ := data.(map[string]any)
	for k, pv := range p {
		if k == "$or" {
			if !anyOf(pv, func(sub map[string]any) bool { return matchBody(sub, data) }) {
				return false
			}
			continue
		}
		child, exists := obj[k]
		switch pv := pv.(type) {
		case map[string]any:
			// A nested policy applies to the nested object, or to any object in an array.
			ok := false
			if list, isList := child.([]any); isList {
				for _, e := range list {
					ok = ok || matchBody(pv, e)
				}
			} else if _, isObj := child.(map[string]any); isObj {
				ok = matchBody(pv, child)
			}
			if !ok {
				return false
			}
		case []any:
			var vals []value
			if list, isList := child.([]any); isList {
				for _, e := range list {
					if v, ok := fromJSON(e); ok {
						vals = append(vals, v)
					}
				}
			} else if v, ok := fromJSON(child); ok {
				vals = []value{v}
			}
			if !matchLeaf(pv, vals, exists) {
				return false
			}
		}
	}
	return true
}

// matchLeaf is true when any condition matches.
func matchLeaf(conds []any, vals []value, exists bool) bool {
	for _, c := range conds {
		if matchCondition(c, vals, exists) {
			return true
		}
	}
	return false
}

func matchCondition(c any, vals []value, exists bool) bool {
	if op, ok := c.(map[string]any); ok {
		for name, arg := range op {
			if name == "exists" {
				return exists == arg.(bool)
			}
			if !exists {
				return false
			}
			if name == "anything-but" {
				for _, v := range vals {
					if matchesAnythingBut(arg, v) {
						return false
					}
				}
				return len(vals) > 0
			}
			for _, v := range vals {
				if matchOperator(name, arg, v) {
					return true
				}
			}
		}
		return false
	}
	if !exists {
		return false
	}
	lit, ok := fromJSON(c)
	if !ok {
		return false
	}
	for _, v := range vals {
		if equalValue(lit, v) {
			return true
		}
	}
	return false
}

func equalValue(lit, v value) bool {
	switch {
	case lit.kind == v.kind:
		return lit.s == v.s && lit.n == v.n && lit.b == v.b
	case lit.kind == 'b' && v.kind == 's':
		return v.s == strconv.FormatBool(lit.b) // a String attribute "true" matches true
	}
	return false
}

func matchOperator(name string, arg any, v value) bool {
	switch name {
	case "prefix":
		return v.kind == 's' && strings.HasPrefix(v.s, arg.(string))
	case "suffix":
		return v.kind == 's' && strings.HasSuffix(v.s, arg.(string))
	case "equals-ignore-case":
		return v.kind == 's' && strings.EqualFold(v.s, arg.(string))
	case "cidr":
		if v.kind != 's' {
			return false
		}
		addr, err := netip.ParseAddr(v.s)
		if err != nil {
			return false
		}
		if prefix, err := netip.ParsePrefix(arg.(string)); err == nil {
			return prefix.Contains(addr)
		}
		single, err := netip.ParseAddr(arg.(string))
		return err == nil && single == addr
	case "numeric":
		return v.kind == 'n' && matchNumeric(arg.([]any), v.n)
	}
	return false
}

func matchNumeric(list []any, n float64) bool {
	for i := 0; i < len(list); i += 2 {
		ref := list[i+1].(float64)
		var ok bool
		switch list[i].(string) {
		case "=":
			ok = n == ref
		case "<":
			ok = n < ref
		case "<=":
			ok = n <= ref
		case ">":
			ok = n > ref
		case ">=":
			ok = n >= ref
		}
		if !ok {
			return false
		}
	}
	return true
}

// matchesAnythingBut reports whether v is one of the values anything-but excludes.
func matchesAnythingBut(arg any, v value) bool {
	switch a := arg.(type) {
	case string, float64:
		lit, _ := fromJSON(a)
		return lit.kind == v.kind && lit.s == v.s && lit.n == v.n
	case []any:
		for _, e := range a {
			if matchesAnythingBut(e, v) {
				return true
			}
		}
	case map[string]any:
		for op, s := range a {
			return matchOperator(op, s, v)
		}
	}
	return false
}

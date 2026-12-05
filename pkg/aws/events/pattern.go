package events

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// Pattern is a compiled EventBridge event pattern. A pattern is an object
// whose keys name event fields. A key holds either an array of conditions
// (the field matches when any one does) or a nested object. All keys must
// match. "$or" holds alternative sub-patterns.
//
// Conditions are exact values (strings, numbers, true, false, null) or one of
// prefix, suffix, equals-ignore-case, wildcard, anything-but, numeric, exists
// and cidr. An event field that is an array matches when any element does.
type Pattern struct{ root *objectPattern }

type objectPattern struct {
	keys map[string]fieldPattern
	or   [][]*objectPattern // each $or: alternatives, one must match
}

type fieldPattern struct {
	leaf []condition
	obj  *objectPattern
}

// condition tests one JSON value; present is false for a missing field.
type condition struct {
	exists *bool // exists: true/false
	match  func(v any) bool
}

// ParsePattern compiles a pattern document. The error text is what
// EventBridge's InvalidEventPatternException shows.
func ParsePattern(doc string) (*Pattern, error) {
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("Event pattern is not valid. Reason: Invalid JSON: %v", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("Event pattern is not valid. Reason: Invalid JSON: unexpected data after the pattern")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Event pattern is not valid. Reason: Event pattern must be a JSON object")
	}
	root, err := parseObject(obj, "")
	if err != nil {
		return nil, fmt.Errorf("Event pattern is not valid. Reason: %v", err)
	}
	return &Pattern{root}, nil
}

// MatchJSON matches an event document. Anything that isn't a JSON object
// doesn't match.
func (p *Pattern) MatchJSON(event []byte) bool {
	var v any
	if err := json.Unmarshal(event, &v); err != nil {
		return false
	}
	return p.Match(v)
}

// Match matches a decoded event (encoding/json's types).
func (p *Pattern) Match(event any) bool { return p.root.match(event) }

func parseObject(obj map[string]any, path string) (*objectPattern, error) {
	o := &objectPattern{keys: map[string]fieldPattern{}}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := obj[k]
		here := path + k
		if k == "$or" {
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("$or must be a non-empty array of patterns at %s", strings.TrimSuffix(path, "."))
			}
			var alts []*objectPattern
			for _, a := range list {
				m, ok := a.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("each $or entry must be an object at %s", strings.TrimSuffix(path, "."))
				}
				alt, err := parseObject(m, path)
				if err != nil {
					return nil, err
				}
				alts = append(alts, alt)
			}
			o.or = append(o.or, alts)
			continue
		}
		switch t := v.(type) {
		case []any:
			conds, err := parseConditions(t, here)
			if err != nil {
				return nil, err
			}
			o.keys[k] = fieldPattern{leaf: conds}
		case map[string]any:
			sub, err := parseObject(t, here+".")
			if err != nil {
				return nil, err
			}
			o.keys[k] = fieldPattern{obj: sub}
		default:
			return nil, fmt.Errorf("%s must be an array of values or a nested object", here)
		}
	}
	return o, nil
}

func parseConditions(list []any, path string) ([]condition, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("empty arrays are not allowed at %s", path)
	}
	conds := make([]condition, 0, len(list))
	for _, item := range list {
		c, err := parseCondition(item, path)
		if err != nil {
			return nil, err
		}
		conds = append(conds, c)
	}
	return conds, nil
}

func parseCondition(item any, path string) (condition, error) {
	switch t := item.(type) {
	case string:
		return condition{match: func(v any) bool { s, ok := v.(string); return ok && s == t }}, nil
	case json.Number:
		return condition{match: func(v any) bool { return numberEquals(v, t) }}, nil
	case bool:
		return condition{match: func(v any) bool { b, ok := v.(bool); return ok && b == t }}, nil
	case nil:
		return condition{match: func(v any) bool { return v == nil }}, nil
	case map[string]any:
		if len(t) != 1 {
			return condition{}, fmt.Errorf("a condition at %s must have exactly one operator, found %d", path, len(t))
		}
		for op, arg := range t {
			return parseOperator(op, arg, path)
		}
	}
	return condition{}, fmt.Errorf("unsupported value in the array at %s", path)
}

func numberEquals(v any, n json.Number) bool {
	f, ok := toFloat(v)
	if !ok {
		return false
	}
	want, err := n.Float64()
	return err == nil && f == want
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	}
	return 0, false
}

func parseOperator(op string, arg any, path string) (condition, error) {
	bad := func(want string) (condition, error) {
		return condition{}, fmt.Errorf("%s needs %s at %s", op, want, path)
	}
	switch op {
	case "exists":
		b, ok := arg.(bool)
		if !ok {
			return bad("true or false")
		}
		return condition{exists: &b}, nil
	case "prefix", "suffix":
		return parseAffix(op, arg, path)
	case "equals-ignore-case":
		s, ok := arg.(string)
		if !ok {
			return bad("a string")
		}
		return condition{match: func(v any) bool { x, ok := v.(string); return ok && strings.EqualFold(x, s) }}, nil
	case "wildcard":
		s, ok := arg.(string)
		if !ok {
			return bad("a string")
		}
		m, err := wildcardMatcher(s)
		if err != nil {
			return condition{}, fmt.Errorf("%v at %s", err, path)
		}
		return condition{match: func(v any) bool { x, ok := v.(string); return ok && m(x) }}, nil
	case "cidr":
		s, ok := arg.(string)
		if !ok {
			return bad("a CIDR block string")
		}
		prefix, err := netip.ParsePrefix(s)
		if err != nil {
			return condition{}, fmt.Errorf("%q isn't a valid CIDR block at %s", s, path)
		}
		return condition{match: func(v any) bool {
			x, ok := v.(string)
			if !ok {
				return false
			}
			addr, err := netip.ParseAddr(x)
			return err == nil && prefix.Contains(addr)
		}}, nil
	case "numeric":
		return parseNumeric(arg, path)
	case "anything-but":
		inner, err := parseAnythingBut(arg, path)
		if err != nil {
			return condition{}, err
		}
		return condition{match: func(v any) bool {
			// Only strings, numbers and booleans are compared; a null
			// or container is not "something else".
			switch v.(type) {
			case string, float64, json.Number, bool:
				return !inner(v)
			}
			return false
		}}, nil
	}
	return condition{}, fmt.Errorf("unsupported operator %q at %s", op, path)
}

func parseAffix(op string, arg any, path string) (condition, error) {
	test := strings.HasPrefix
	if op == "suffix" {
		test = strings.HasSuffix
	}
	switch t := arg.(type) {
	case string:
		return condition{match: func(v any) bool { s, ok := v.(string); return ok && test(s, t) }}, nil
	case map[string]any:
		if s, ok := t["equals-ignore-case"].(string); ok && len(t) == 1 {
			s = strings.ToLower(s)
			return condition{match: func(v any) bool { x, ok := v.(string); return ok && test(strings.ToLower(x), s) }}, nil
		}
	}
	return condition{}, fmt.Errorf("%s needs a string or {\"equals-ignore-case\": string} at %s", op, path)
}

// parseAnythingBut returns the test that anything-but negates.
func parseAnythingBut(arg any, path string) (func(v any) bool, error) {
	lit := func(item any) (func(v any) bool, error) {
		switch t := item.(type) {
		case string:
			return func(v any) bool { s, ok := v.(string); return ok && s == t }, nil
		case json.Number:
			return func(v any) bool { return numberEquals(v, t) }, nil
		case bool:
			return func(v any) bool { b, ok := v.(bool); return ok && b == t }, nil
		}
		return nil, fmt.Errorf("anything-but takes strings, numbers or booleans at %s", path)
	}
	switch t := arg.(type) {
	case []any:
		if len(t) == 0 {
			return nil, fmt.Errorf("anything-but needs a non-empty list at %s", path)
		}
		var tests []func(any) bool
		for _, item := range t {
			f, err := lit(item)
			if err != nil {
				return nil, err
			}
			tests = append(tests, f)
		}
		return func(v any) bool {
			for _, f := range tests {
				if f(v) {
					return true
				}
			}
			return false
		}, nil
	case map[string]any:
		if len(t) != 1 {
			return nil, fmt.Errorf("anything-but takes one of prefix, suffix, wildcard or equals-ignore-case at %s", path)
		}
		for op, a := range t {
			switch op {
			case "prefix", "suffix", "wildcard", "equals-ignore-case":
				c, err := parseOperator(op, a, path)
				if err != nil {
					return nil, err
				}
				return c.match, nil
			}
		}
		return nil, fmt.Errorf("anything-but takes one of prefix, suffix, wildcard or equals-ignore-case at %s", path)
	}
	return lit(arg)
}

// wildcardMatcher compiles a pattern where * matches any run of characters
// and \\ and \* are literal backslash and star.
func wildcardMatcher(p string) (func(string) bool, error) {
	var parts []string // literal chunks between stars
	var cur strings.Builder
	for i := 0; i < len(p); i++ {
		switch {
		case p[i] == '\\' && i+1 < len(p) && (p[i+1] == '*' || p[i+1] == '\\'):
			cur.WriteByte(p[i+1])
			i++
		case p[i] == '\\':
			return nil, fmt.Errorf("a backslash in a wildcard must escape * or a backslash")
		case p[i] == '*':
			if i > 0 && p[i-1] == '*' {
				return nil, fmt.Errorf("a wildcard can't have two * in a row")
			}
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(p[i])
		}
	}
	parts = append(parts, cur.String())
	return func(s string) bool {
		if len(parts) == 1 {
			return s == parts[0]
		}
		if !strings.HasPrefix(s, parts[0]) {
			return false
		}
		s = s[len(parts[0]):]
		last := parts[len(parts)-1]
		for _, mid := range parts[1 : len(parts)-1] {
			i := strings.Index(s, mid)
			if i < 0 {
				return false
			}
			s = s[i+len(mid):]
		}
		return strings.HasSuffix(s, last) && len(s) >= len(last)
	}, nil
}

func parseNumeric(arg any, path string) (condition, error) {
	list, ok := arg.([]any)
	if !ok || len(list) == 0 || len(list) > 4 || len(list)%2 != 0 {
		return condition{}, fmt.Errorf("numeric needs [operator, number] or [operator, number, operator, number] at %s", path)
	}
	type bound struct {
		op string
		n  float64
	}
	var bounds []bound
	for i := 0; i < len(list); i += 2 {
		op, ok := list[i].(string)
		num, ok2 := list[i+1].(json.Number)
		if !ok || !ok2 {
			return condition{}, fmt.Errorf("numeric needs [operator, number] pairs at %s", path)
		}
		switch op {
		case "=", "<", "<=", ">", ">=":
		default:
			return condition{}, fmt.Errorf("numeric operator %q isn't one of =, <, <=, >, >= at %s", op, path)
		}
		f, err := num.Float64()
		if err != nil {
			return condition{}, fmt.Errorf("numeric value %q isn't a number at %s", num, path)
		}
		bounds = append(bounds, bound{op, f})
	}
	if len(bounds) == 2 {
		lower := bounds[0].op == ">" || bounds[0].op == ">="
		upper := bounds[1].op == "<" || bounds[1].op == "<="
		if !lower || !upper {
			return condition{}, fmt.Errorf("a numeric range needs a > or >= bound then a < or <= bound at %s", path)
		}
	}
	return condition{match: func(v any) bool {
		f, ok := toFloat(v)
		if !ok {
			return false
		}
		for _, b := range bounds {
			var pass bool
			switch b.op {
			case "=":
				pass = f == b.n
			case "<":
				pass = f < b.n
			case "<=":
				pass = f <= b.n
			case ">":
				pass = f > b.n
			case ">=":
				pass = f >= b.n
			}
			if !pass {
				return false
			}
		}
		return true
	}}, nil
}

// --- matching ---

func (o *objectPattern) match(ev any) bool {
	if list, ok := ev.([]any); ok && len(list) > 0 {
		for _, e := range list {
			if o.match(e) {
				return true
			}
		}
		return false
	}
	m, _ := ev.(map[string]any)
	for k, fp := range o.keys {
		v, present := m[k]
		if fp.obj != nil {
			if !present {
				v = map[string]any(nil)
			}
			if !fp.obj.match(v) {
				return false
			}
			continue
		}
		if !matchLeaf(fp.leaf, v, present) {
			return false
		}
	}
	for _, alts := range o.or {
		ok := false
		for _, a := range alts {
			if a.match(m) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func matchLeaf(conds []condition, v any, present bool) bool {
	values := []any{v}
	if arr, ok := v.([]any); ok {
		values = arr
	}
	for _, c := range conds {
		switch {
		case c.exists != nil:
			if *c.exists == present {
				return true
			}
		case !present:
		default:
			for _, x := range values {
				if c.match(x) {
					return true
				}
			}
		}
	}
	return false
}

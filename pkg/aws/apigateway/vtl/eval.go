package vtl

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Execute runs the template. vars are the top-level references ($input,
// $context, ...); #set adds to a copy.
func (t *Template) Execute(vars map[string]any) (string, error) {
	e := &evaluator{vars: map[string]any{}}
	for k, v := range vars {
		e.vars[k] = v
	}
	if err := e.run(t.nodes); err != nil {
		return "", err
	}
	return e.out.String(), nil
}

type evaluator struct {
	vars map[string]any
	out  strings.Builder
}

func (e *evaluator) run(nodes []node) error {
	for _, n := range nodes {
		switch n := n.(type) {
		case textNode:
			e.out.WriteString(string(n))
		case refNode:
			v, defined, err := e.evalRef(n.ref)
			if err != nil {
				return err
			}
			switch {
			case !defined && !n.quiet:
				e.out.WriteString(n.raw)
			case v != nil:
				e.out.WriteString(Format(v))
			}
		case setNode:
			v, err := e.eval(n.expr)
			if err != nil {
				return err
			}
			e.vars[n.name] = v
		case ifNode:
			done := false
			for i, c := range n.conds {
				v, err := e.eval(c)
				if err != nil {
					return err
				}
				if Truthy(v) {
					if err := e.run(n.blocks[i]); err != nil {
						return err
					}
					done = true
					break
				}
			}
			if !done {
				if err := e.run(n.other); err != nil {
					return err
				}
			}
		case foreachNode:
			list, err := e.eval(n.list)
			if err != nil {
				return err
			}
			items := iterate(list)
			prev, had := e.vars["foreach"]
			for i, item := range items {
				e.vars[n.name] = item
				e.vars["foreach"] = map[string]any{
					"index": float64(i), "count": float64(i + 1),
					"hasNext": i < len(items)-1, "first": i == 0, "last": i == len(items)-1,
				}
				e.vars["velocityCount"] = float64(i + 1)
				if err := e.run(n.body); err != nil {
					return err
				}
			}
			if had {
				e.vars["foreach"] = prev
			} else {
				delete(e.vars, "foreach")
			}
		}
	}
	return nil
}

func iterate(v any) []any {
	switch v := v.(type) {
	case []any:
		return v
	case map[string]any:
		keys := sortedKeys(v)
		out := make([]any, len(keys))
		for i, k := range keys {
			out[i] = v[k]
		}
		return out
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// evalRef reads a reference. defined is false when the top-level name was
// never set, which Velocity prints as the reference's own text.
func (e *evaluator) evalRef(r *ref) (v any, defined bool, err error) {
	v, ok := e.vars[r.name]
	if !ok {
		return nil, false, nil
	}
	for _, st := range r.steps {
		if v == nil {
			return nil, true, nil
		}
		if st.isIdx {
			idx, err := e.eval(st.index)
			if err != nil {
				return nil, true, err
			}
			v = index(v, idx)
			continue
		}
		var args []any
		for _, a := range st.args {
			av, err := e.eval(a)
			if err != nil {
				return nil, true, err
			}
			args = append(args, av)
		}
		if st.call {
			if v, err = callMethod(v, r.name, st.prop, args); err != nil {
				return nil, true, err
			}
		} else {
			v = property(v, st.prop)
		}
	}
	return v, true, nil
}

func index(v, idx any) any {
	switch v := v.(type) {
	case []any:
		if f, ok := toNumber(idx); ok && int(f) >= 0 && int(f) < len(v) {
			return v[int(f)]
		}
	case map[string]any:
		return v[Format(idx)]
	case Object:
		got, _ := v.Get(Format(idx))
		return got
	}
	return nil
}

func property(v any, name string) any {
	switch v := v.(type) {
	case map[string]any:
		return v[name]
	case map[string]string:
		if s, ok := v[name]; ok {
			return s
		}
		return nil
	case Object:
		got, _ := v.Get(name)
		return got
	case []any:
		if name == "empty" {
			return len(v) == 0
		}
	}
	return nil
}

func (e *evaluator) eval(x expr) (any, error) {
	switch x := x.(type) {
	case lit:
		return x.v, nil
	case *ref:
		v, _, err := e.evalRef(x)
		return v, err
	case interp:
		sub := &evaluator{vars: e.vars}
		if err := sub.run(x.parts); err != nil {
			return nil, err
		}
		return sub.out.String(), nil
	case listExpr:
		out := make([]any, 0, len(x.items))
		for _, it := range x.items {
			v, err := e.eval(it)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case rangeExpr:
		from, err := e.eval(x.from)
		if err != nil {
			return nil, err
		}
		to, err := e.eval(x.to)
		if err != nil {
			return nil, err
		}
		a, ok1 := toNumber(from)
		b, ok2 := toNumber(to)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("a range needs numbers at both ends")
		}
		out := []any{}
		if a <= b {
			for i := a; i <= b; i++ {
				out = append(out, i)
			}
		} else {
			for i := a; i >= b; i-- {
				out = append(out, i)
			}
		}
		return out, nil
	case mapExpr:
		out := map[string]any{}
		for i := range x.keys {
			k, err := e.eval(x.keys[i])
			if err != nil {
				return nil, err
			}
			v, err := e.eval(x.vals[i])
			if err != nil {
				return nil, err
			}
			out[Format(k)] = v
		}
		return out, nil
	case notExpr:
		v, err := e.eval(x.e)
		return !Truthy(v), err
	case negExpr:
		v, err := e.eval(x.e)
		if f, ok := toNumber(v); ok {
			return -f, err
		}
		return nil, err
	case binExpr:
		return e.binary(x)
	}
	return nil, fmt.Errorf("the template has an expression aws-local can't run")
}

func (e *evaluator) binary(x binExpr) (any, error) {
	l, err := e.eval(x.l)
	if err != nil {
		return nil, err
	}
	switch x.op {
	case "&&":
		if !Truthy(l) {
			return false, nil
		}
		r, err := e.eval(x.r)
		return Truthy(r), err
	case "||":
		if Truthy(l) {
			return true, nil
		}
		r, err := e.eval(x.r)
		return Truthy(r), err
	}
	r, err := e.eval(x.r)
	if err != nil {
		return nil, err
	}
	switch x.op {
	case "==":
		return equal(l, r), nil
	case "!=":
		return !equal(l, r), nil
	}
	a, ok1 := toNumber(l)
	b, ok2 := toNumber(r)
	if x.op == "+" && !(ok1 && ok2) {
		if l == nil && r == nil {
			return nil, nil
		}
		return Format(l) + Format(r), nil
	}
	if !ok1 || !ok2 {
		return false, nil // Velocity compares only numbers; anything else is false
	}
	switch x.op {
	case "<":
		return a < b, nil
	case ">":
		return a > b, nil
	case "<=":
		return a <= b, nil
	case ">=":
		return a >= b, nil
	case "+":
		return a + b, nil
	case "-":
		return a - b, nil
	case "*":
		return a * b, nil
	case "/", "%":
		if b == 0 {
			return nil, fmt.Errorf("the template divides by zero")
		}
		if x.op == "%" {
			return math.Mod(a, b), nil
		}
		if a == math.Trunc(a) && b == math.Trunc(b) {
			return math.Trunc(a / b), nil
		}
		return a / b, nil
	}
	return nil, fmt.Errorf("the template has an operator %q aws-local can't run", x.op)
}

// Truthy is Velocity's truth: anything but null and false.
func Truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	}
	return true
}

func toNumber(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

func equal(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if x, ok := toNumber(a); ok {
		if y, ok := toNumber(b); ok {
			return x == y
		}
	}
	if x, ok := a.(bool); ok {
		y, ok := b.(bool)
		return ok && x == y
	}
	return Format(a) == Format(b)
}

// Format is how Velocity prints a value: numbers without a trailing .0, maps
// as {k=v}, lists as [a, b], null as nothing.
func Format(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e15 {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case []any:
		parts := make([]string, len(v))
		for i, it := range v {
			parts[i] = Format(it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		parts := make([]string, 0, len(v))
		for _, k := range sortedKeys(v) {
			parts = append(parts, k+"="+Format(v[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case map[string]string:
		m := map[string]any{}
		for k, s := range v {
			m[k] = s
		}
		return Format(m)
	}
	return fmt.Sprint(v)
}

// callMethod runs a method on a value. recvName is the template's name for
// the top-level receiver, for error messages.
func callMethod(recv any, recvName, name string, args []any) (any, error) {
	unsupported := func() (any, error) {
		return nil, &UnsupportedError{fmt.Sprintf("The method $%s.%s()", recvName, name)}
	}
	argStr := func(i int) string {
		if i < len(args) {
			return Format(args[i])
		}
		return ""
	}
	switch v := recv.(type) {
	case Object:
		return v.Call(name, args)
	case string:
		switch name {
		case "toString", "trim":
			if name == "trim" {
				return strings.TrimSpace(v), nil
			}
			return v, nil
		case "length":
			return float64(len([]rune(v))), nil
		case "isEmpty":
			return v == "", nil
		case "equals":
			return v == argStr(0), nil
		case "equalsIgnoreCase":
			return strings.EqualFold(v, argStr(0)), nil
		case "contains":
			return strings.Contains(v, argStr(0)), nil
		case "startsWith":
			return strings.HasPrefix(v, argStr(0)), nil
		case "endsWith":
			return strings.HasSuffix(v, argStr(0)), nil
		case "toLowerCase":
			return strings.ToLower(v), nil
		case "toUpperCase":
			return strings.ToUpper(v), nil
		case "concat":
			return v + argStr(0), nil
		case "indexOf":
			return float64(strings.Index(v, argStr(0))), nil
		case "replace", "replaceAll":
			return strings.ReplaceAll(v, argStr(0), argStr(1)), nil
		case "split":
			var out []any
			for _, p := range strings.Split(v, argStr(0)) {
				out = append(out, p)
			}
			return out, nil
		case "substring":
			r := []rune(v)
			from, _ := toNumber(args[0])
			to := float64(len(r))
			if len(args) > 1 {
				to, _ = toNumber(args[1])
			}
			if from < 0 || to > float64(len(r)) || from > to {
				return nil, fmt.Errorf("substring(%v, %v) is out of range for %q", from, to, v)
			}
			return string(r[int(from):int(to)]), nil
		}
	case map[string]any:
		switch name {
		case "get":
			return v[argStr(0)], nil
		case "put":
			v[argStr(0)] = args[1]
			return nil, nil
		case "containsKey":
			_, ok := v[argStr(0)]
			return ok, nil
		case "keySet":
			var out []any
			for _, k := range sortedKeys(v) {
				out = append(out, k)
			}
			return out, nil
		case "values":
			return iterate(v), nil
		case "size":
			return float64(len(v)), nil
		case "isEmpty":
			return len(v) == 0, nil
		case "remove":
			delete(v, argStr(0))
			return nil, nil
		case "toString":
			return Format(v), nil
		}
	case map[string]string:
		m := map[string]any{}
		for k, s := range v {
			m[k] = s
		}
		return callMethod(m, recvName, name, args)
	case []any:
		switch name {
		case "size":
			return float64(len(v)), nil
		case "isEmpty":
			return len(v) == 0, nil
		case "get":
			f, _ := toNumber(args[0])
			if int(f) < 0 || int(f) >= len(v) {
				return nil, nil
			}
			return v[int(f)], nil
		case "contains":
			for _, it := range v {
				if equal(it, args[0]) {
					return true, nil
				}
			}
			return false, nil
		case "toString":
			return Format(v), nil
		}
	case float64:
		switch name {
		case "toString":
			return Format(v), nil
		case "intValue":
			return math.Trunc(v), nil
		}
	case bool:
		if name == "toString" {
			return Format(v), nil
		}
	}
	return unsupported()
}

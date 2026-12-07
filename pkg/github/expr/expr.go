// Package expr evaluates GitHub Actions expressions (the text inside
// ${{ }}) for what github-local decides itself: a job's if:, its matrix, its
// name and runs-on. Steps are the runner's: it evaluates their expressions.
//
// The language is GitHub's (docs: "Evaluate expressions in workflows and
// actions"): literals, contexts with . [] and the * filter, ! < <= > >= ==
// != && ||, and the functions contains, startsWith, endsWith, format, join,
// toJSON, fromJSON and the status functions. Comparisons are loose, as
// GitHub's are: strings ignore case, and mixed types compare as numbers.
package expr

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Env is what an expression can use: its contexts by name (github, needs,
// matrix …), and the status functions, which only a job's if: has.
type Env struct {
	Contexts map[string]any
	// Status answers success(), failure(), always() and cancelled(); nil
	// where they're not allowed.
	Status func(name string) bool
}

// Eval evaluates an expression, without its ${{ }}.
func Eval(src string, env Env) (any, error) {
	p := &parser{src: src}
	if err := p.lex(); err != nil {
		return nil, err
	}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.toks) {
		return nil, fmt.Errorf("unexpected %q in %s", p.toks[p.pos].text, src)
	}
	v, err := n(&env)
	if err != nil {
		return nil, err
	}
	if f, ok := v.(filtered); ok {
		return []any(f), nil
	}
	return v, nil
}

// Truthy is GitHub's truthiness: false, 0, NaN, "" and null are false.
func Truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0 && !math.IsNaN(v)
	case int:
		return v != 0
	case string:
		return v != ""
	}
	return true
}

// String converts a value as GitHub does where an expression's value goes
// into text: null is empty, and whole numbers have no decimals.
func String(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e15 {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	case string:
		return v
	case []any, filtered:
		return "Array"
	}
	return "Object"
}

// Equal is GitHub's == : strings ignore case, null, booleans, numbers and
// strings of different types compare as numbers, and objects and arrays are
// equal only to themselves.
func Equal(a, b any) bool {
	a, b = normalize(a), normalize(b)
	switch x := a.(type) {
	case string:
		if y, ok := b.(string); ok {
			return strings.EqualFold(x, y)
		}
	case *Object:
		y, ok := b.(*Object)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		return ok && len(x) == len(y) && (len(x) == 0 || &x[0] == &y[0])
	}
	if isComposite(b) {
		return false
	}
	if a == nil && b == nil {
		return true
	}
	return number(a) == number(b)
}

// DeepEqual compares values by content: what a matrix's exclude and include
// match on.
func DeepEqual(a, b any) bool {
	a, b = normalize(a), normalize(b)
	switch x := a.(type) {
	case *Object:
		y, ok := b.(*Object)
		if !ok || x.Len() != y.Len() {
			return false
		}
		for _, k := range x.Keys() {
			yv, found := y.Get(k)
			xv, _ := x.Get(k)
			if !found || !DeepEqual(xv, yv) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !DeepEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	return Equal(a, b)
}

func isComposite(v any) bool {
	switch v.(type) {
	case *Object, []any:
		return true
	}
	return false
}

// normalize turns the Go values callers pass (ints, plain maps, string
// slices) into the evaluator's: float64, *Object and []any.
func normalize(v any) any {
	switch v := v.(type) {
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case map[string]any:
		o := NewObject()
		for _, k := range sortedKeys(v) {
			o.Set(k, normalize(v[k]))
		}
		return o
	case map[string]string:
		o := NewObject()
		m := make(map[string]any, len(v))
		for k, s := range v {
			m[k] = s
		}
		for _, k := range sortedKeys(m) {
			o.Set(k, v[k])
		}
		return o
	case []string:
		out := make([]any, len(v))
		for i, s := range v {
			out[i] = s
		}
		return out
	case filtered:
		return []any(v)
	case []any:
		for i, e := range v {
			v[i] = normalize(e)
		}
		return v
	}
	return v
}

// number is GitHub's conversion to a number: null 0, booleans 1 and 0,
// strings parsed (empty is 0), anything else NaN.
func number(v any) float64 {
	switch v := normalize(v).(type) {
	case nil:
		return 0
	case bool:
		if v {
			return 1
		}
		return 0
	case float64:
		return v
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if f, ok := parseNumber(s); ok {
			return f
		}
	}
	return math.NaN()
}

func parseNumber(s string) (float64, bool) {
	if h, ok := strings.CutPrefix(strings.ToLower(s), "0x"); ok {
		n, err := strconv.ParseInt(h, 16, 64)
		return float64(n), err == nil
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

// compare orders two values for < <= > >=: strings by text (ignoring case),
// anything else as numbers. ok is false when they can't be ordered.
func compare(a, b any) (int, bool) {
	a, b = normalize(a), normalize(b)
	if isComposite(a) || isComposite(b) {
		return 0, false
	}
	if x, ok := a.(string); ok {
		if y, ok := b.(string); ok {
			return strings.Compare(strings.ToLower(x), strings.ToLower(y)), true
		}
	}
	x, y := number(a), number(b)
	if math.IsNaN(x) || math.IsNaN(y) {
		return 0, false
	}
	switch {
	case x < y:
		return -1, true
	case x > y:
		return 1, true
	}
	return 0, true
}

// filtered is the result of a * filter: property access maps over it.
type filtered []any

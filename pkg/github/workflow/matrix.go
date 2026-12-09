package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/6cclab/stackyard/pkg/github/expr"
)

// MaxMatrixJobs is how many jobs one matrix can make, as on GitHub.
const MaxMatrixJobs = 256

// Strategy is a job's strategy, evaluated: its matrix's combinations and
// how they run.
type Strategy struct {
	// Legs are the matrix's combinations, each one job's matrix context,
	// in GitHub's order. Nil when the strategy has no matrix.
	Legs        []*expr.Object
	FailFast    bool
	MaxParallel int // 0 runs every leg at once
}

// Interpolate evaluates a string's ${{ }}: a lone expression keeps its
// value's type, and text around expressions makes a string.
func Interpolate(s string, env expr.Env) (any, error) {
	e, ok := Expression(s)
	if !ok {
		return s, nil
	}
	return expr.Eval(e, env)
}

// Value converts a YAML node to a value, evaluating each string with
// ${{ }} in it. Mappings keep their key order.
func Value(n *yaml.Node, env expr.Env) (any, error) {
	if n == nil {
		return nil, nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return Value(n.Content[0], env)
	case yaml.AliasNode:
		return Value(n.Alias, env)
	case yaml.MappingNode:
		o := expr.NewObject()
		for k, v := range pairs(n) {
			val, err := Value(v, env)
			if err != nil {
				return nil, err
			}
			o.Set(k, val)
		}
		return o, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, e := range n.Content {
			val, err := Value(e, env)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	}
	switch n.ShortTag() {
	case "!!null":
		return nil, nil
	case "!!bool":
		if b, err := strconv.ParseBool(n.Value); err == nil {
			return b, nil
		}
	case "!!int", "!!float":
		if f, err := strconv.ParseFloat(n.Value, 64); err == nil {
			return f, nil
		}
	}
	return Interpolate(n.Value, env)
}

// EvalStrategy evaluates a job's strategy: in env, which has the contexts a
// strategy can use (github, needs, inputs, vars).
func EvalStrategy(n *yaml.Node, env expr.Env) (*Strategy, error) {
	v, err := Value(n, env)
	if err != nil {
		return nil, err
	}
	o, ok := v.(*expr.Object)
	if !ok {
		return nil, errors.New("strategy is a mapping")
	}
	s := &Strategy{FailFast: true}
	if ff, found := o.Get("fail-fast"); found && ff != nil {
		s.FailFast = expr.Truthy(ff)
	}
	if mp, found := o.Get("max-parallel"); found && mp != nil {
		f, err := strconv.ParseFloat(expr.String(mp), 64)
		if err != nil || f < 1 {
			return nil, fmt.Errorf("max-parallel is %s, not a number of jobs", expr.String(mp))
		}
		s.MaxParallel = int(f)
	}
	m, found := o.Get("matrix")
	if !found || m == nil {
		return s, nil
	}
	matrix, ok := m.(*expr.Object)
	if !ok {
		return nil, fmt.Errorf("strategy.matrix is %s, not a mapping", expr.String(m))
	}
	if s.Legs, err = Expand(matrix); err != nil {
		return nil, err
	}
	return s, nil
}

// Expand makes a matrix's combinations, as GitHub does: every combination
// of its vectors (the first key varies slowest), less those an exclude
// entry matches in part, then each include entry added to every
// combination whose original values it doesn't change, or as a combination
// of its own when it fits none.
func Expand(matrix *expr.Object) ([]*expr.Object, error) {
	var include, exclude []any
	var vectors []string
	for _, k := range matrix.Keys() {
		v, _ := matrix.Get(k)
		switch strings.ToLower(k) {
		case "include", "exclude":
			list, err := entries(k, v)
			if err != nil {
				return nil, err
			}
			if strings.EqualFold(k, "include") {
				include = list
			} else {
				exclude = list
			}
			continue
		}
		list, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("matrix.%s is %s, not a list", k, expr.String(v))
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("matrix.%s has no values", k)
		}
		vectors = append(vectors, k)
	}
	if len(vectors) == 0 && len(include) == 0 {
		return nil, errors.New("the matrix has no values")
	}

	var legs []*expr.Object
	if len(vectors) > 0 {
		legs = []*expr.Object{expr.NewObject()}
		for _, k := range vectors {
			v, _ := matrix.Get(k)
			var next []*expr.Object
			for _, leg := range legs {
				for _, value := range v.([]any) {
					c := leg.Clone()
					c.Set(k, value)
					next = append(next, c)
				}
			}
			legs = next
			if len(legs) > MaxMatrixJobs {
				break
			}
		}
	}
	kept := legs[:0]
	for _, leg := range legs {
		excluded := false
		for _, e := range exclude {
			if matches(leg, e.(*expr.Object)) {
				excluded = true
				break
			}
		}
		if !excluded {
			kept = append(kept, leg)
		}
	}
	legs = kept
	originals := len(legs)
	for _, e := range include {
		entry := e.(*expr.Object)
		added := false
		for _, leg := range legs[:originals] {
			if overwrites(leg, entry, vectors) {
				continue
			}
			for _, k := range entry.Keys() {
				v, _ := entry.Get(k)
				leg.Set(k, v)
			}
			added = true
		}
		if !added {
			legs = append(legs, entry.Clone())
		}
	}
	if len(legs) == 0 {
		return nil, errors.New("the matrix's exclude leaves no jobs")
	}
	if len(legs) > MaxMatrixJobs {
		return nil, fmt.Errorf("the matrix makes more than %d jobs", MaxMatrixJobs)
	}
	return legs, nil
}

func entries(key string, v any) ([]any, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("matrix.%s is %s, not a list", key, expr.String(v))
	}
	for _, e := range list {
		if _, ok := e.(*expr.Object); !ok {
			return nil, fmt.Errorf("matrix.%s has %s, not a mapping", key, expr.String(e))
		}
	}
	return list, nil
}

// matches reports whether every value an exclude entry names is the leg's.
func matches(leg, entry *expr.Object) bool {
	for _, k := range entry.Keys() {
		want, _ := entry.Get(k)
		got, found := leg.Get(k)
		if !found || !expr.DeepEqual(got, want) {
			return false
		}
	}
	return true
}

// overwrites reports whether an include entry would change one of the
// leg's original values (those from the matrix's vectors).
func overwrites(leg, entry *expr.Object, vectors []string) bool {
	for _, k := range entry.Keys() {
		isVector := false
		for _, v := range vectors {
			if strings.EqualFold(v, k) {
				isVector = true
			}
		}
		if !isVector {
			continue
		}
		want, _ := entry.Get(k)
		got, found := leg.Get(k)
		if found && !expr.DeepEqual(got, want) {
			return true
		}
	}
	return false
}

// LegValues are a leg's values as its job's name shows them: test (ubuntu,
// 20). An object or a list shows as its JSON.
func LegValues(leg *expr.Object) string {
	parts := make([]string, 0, leg.Len())
	for _, k := range leg.Keys() {
		v, _ := leg.Get(k)
		switch v.(type) {
		case *expr.Object, []any:
			data, _ := jsonCompact(v)
			parts = append(parts, data)
		default:
			parts = append(parts, expr.String(v))
		}
	}
	return strings.Join(parts, ", ")
}

func jsonCompact(v any) (string, error) {
	data, err := json.Marshal(v)
	return string(data), err
}

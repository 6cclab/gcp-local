package asl

import (
	"maps"
	"math"
	"slices"
	"time"
)

// matches reports whether a Choice rule applies. A JSONata rule has a
// Condition; a JSONPath rule compares a Variable.
func (r *Run) matches(env Env, state, rule Object) (bool, error) {
	if r.language(state) != JSONata {
		return env.Choice(rule), nil
	}
	if condition, ok := rule["Condition"].(bool); ok {
		return condition, nil
	}
	value, err := r.query(r.input).Eval(String(rule, "Condition"))
	if err != nil {
		return false, err
	}
	matched, ok := value.(bool)
	if !ok {
		return false, queryErrorf("The Choice condition must evaluate to a boolean, not %s.", jsonString(value))
	}
	return matched, nil
}

// duration reads a seconds field that, in a JSONata state, may be an
// expression.
func (r *Run) duration(env Env, state Object, field string) (time.Duration, error) {
	if r.language(state) != JSONata {
		return Duration(env, state, field)
	}
	value, exists := state[field]
	if !exists {
		return 0, nil
	}
	number, err := r.query(r.input).Number(value)
	if err != nil {
		return 0, err
	}
	if number < 0 || number != math.Trunc(number) || number > math.MaxInt32 {
		return 0, queryErrorf("%s must be a nonnegative integer.", field)
	}
	return time.Duration(number) * time.Second, nil
}

// queryAssign evaluates the Assign of a state, Choice rule or Catch rule. All
// values see the variables as they were before the state.
func (r *Run) queryAssign(fields Object, q Query) (Object, error) {
	assignments, _ := fields["Assign"].(Object)
	updates := Object{}
	for _, name := range slices.Sorted(maps.Keys(assignments)) {
		value, err := q.Template(assignments[name])
		if err != nil {
			return nil, err
		}
		updates[name] = value
	}
	return updates, nil
}

// queryOutput evaluates the Output and Assign of a JSONata state. Without an
// Output, the state passes on its result (its input, for states with no result).
func (r *Run) queryOutput(fields Object, kind string, result any) (any, Object, error) {
	q := r.query(r.input)
	if kind == "Task" || kind == "Parallel" || kind == "Map" {
		q.Result, q.HasResult = result, true
	}
	updates, err := r.queryAssign(fields, q)
	if err != nil {
		return nil, nil, err
	}
	output := result
	if template, ok := fields["Output"]; ok {
		if output, err = q.Template(template); err != nil {
			return nil, nil, err
		}
	}
	return output, updates, nil
}

// queryCatch applies a JSONata Catch rule: its Output defaults to the error
// output, and its Assign sees $states.errorOutput.
func (r *Run) queryCatch(catcher Object, failure *Failure) (any, error) {
	q := r.query(r.input)
	q.ErrorOutput, q.HasError = Object{"Error": failure.Error, "Cause": failure.Cause}, true
	var output any = q.ErrorOutput
	if template, ok := catcher["Output"]; ok {
		resolved, err := q.Template(template)
		if err != nil {
			return nil, err
		}
		output = resolved
	}
	updates, err := r.queryAssign(catcher, q)
	if err != nil {
		return nil, err
	}
	maps.Copy(r.vars, updates)
	return output, nil
}

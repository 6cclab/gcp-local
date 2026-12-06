package workflows

// A workflow's source (YAML or JSON) parsed into a program, with the checks
// Cloud Workflows makes at deploy time: syntax, step names, jump targets,
// expressions and function names.

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Program is a parsed workflow: its subworkflows by name; main is the one
// an execution starts.
type Program struct {
	Subs map[string]*Sub
}

// Sub is a subworkflow.
type Sub struct {
	Name   string
	Params []Param
	Steps  []*Step
}

// Param is a parameter of a subworkflow, with its default if it has one.
type Param struct {
	Name       string
	Default    *tmpl
	HasDefault bool
}

// Step is one step. A step does one thing (assign, call, steps, switch,
// for, try, parallel, return, raise) and may then jump with next.
func (st *Step) historyLabel() string {
	if st.Name != "" {
		return st.Name
	}
	return st.historyName
}

type Step struct {
	historyName string
	Name        string

	Assign    []assignment
	Call      string
	Args      map[string]*tmpl
	Result    string
	Steps     []*Step
	Switch    []*Case
	For       *ForSpec
	Try       *Step // the body of a try
	Except    *Step
	ExceptVar string
	Retry     *tmpl
	Parallel  *ParallelSpec
	Return    *tmpl
	Raise     *tmpl
	Next      string

	kind string
}

// Case is one branch of a switch: a condition and what to do.
type Case struct {
	Condition *tmpl
	Body      *Step
}

// ForSpec is a for loop over a list (In) or an inclusive range.
type ForSpec struct {
	Value, Index string
	In           *tmpl
	RangeFrom    *tmpl
	RangeTo      *tmpl
	Steps        []*Step
}

// ParallelSpec runs branches, or the iterations of a for loop, at once.
type ParallelSpec struct {
	Shared      []string
	Limit       int
	ContinueAll bool
	Branches    []*Step // each a named step holding steps
	For         *ForSpec
}

type assignment struct {
	target node // a dotted name, possibly indexed
	value  *tmpl
}

// tmpl is a value in the source: a literal, an expression, or a list or map
// holding either.
type tmpl struct {
	lit  any
	expr node
	list []*tmpl
	m    map[string]*tmpl
	kind byte // 'l'it, 'e'xpr, 'a'rray, 'm'ap
}

func (t *tmpl) eval(c evalCtx) (any, error) {
	if t == nil {
		return nil, nil
	}
	switch t.kind {
	case 'e':
		v, err := evalNode(c, t.expr)
		if err != nil {
			return nil, err
		}
		return v, nil
	case 'a':
		out := make([]any, len(t.list))
		for i, e := range t.list {
			v, err := e.eval(c)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	case 'm':
		out := make(map[string]any, len(t.m))
		for k, e := range t.m {
			v, err := e.eval(c)
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
		return out, nil
	}
	return copyVal(t.lit), nil
}

// SourceError is a problem found in a workflow's source.
type SourceError struct{ Msg string }

func (e *SourceError) Error() string { return e.Msg }

func srcErr(format string, a ...any) error { return &SourceError{fmt.Sprintf(format, a...)} }

// Parse reads a workflow's source, YAML or JSON, and checks it.
func Parse(source string) (*Program, error) {
	if strings.TrimSpace(source) == "" {
		return nil, srcErr("The workflow source is empty. Add a main workflow with steps.")
	}
	var doc any
	if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
		return nil, srcErr("The source isn't valid YAML or JSON: %s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	doc = normalize(doc)
	p := &Program{Subs: map[string]*Sub{}}
	switch d := doc.(type) {
	case []any: // steps with no main
		sub, err := parseSub("main", map[string]any{"steps": d})
		if err != nil {
			return nil, err
		}
		p.Subs["main"] = sub
	case map[string]any:
		if _, ok := d["steps"]; ok {
			sub, err := parseSub("main", d)
			if err != nil {
				return nil, err
			}
			p.Subs["main"] = sub
			break
		}
		names := make([]string, 0, len(d))
		for name := range d {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			body, ok := d[name].(map[string]any)
			if !ok {
				return nil, srcErr("%s: a subworkflow is a map with steps (and params). Got a %s.", name, typeName(d[name]))
			}
			sub, err := parseSub(name, body)
			if err != nil {
				return nil, err
			}
			p.Subs[name] = sub
		}
	default:
		return nil, srcErr("The source must define a main workflow with steps.")
	}
	main := p.Subs["main"]
	if main == nil {
		return nil, srcErr("The source has no main workflow. Define main with its steps.")
	}
	if len(main.Params) > 1 {
		return nil, srcErr("main takes at most one parameter: the execution argument. It has %d.", len(main.Params))
	}
	for _, sub := range p.Subs {
		if err := p.check(sub); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func parseSub(name string, m map[string]any) (*Sub, error) {
	sub := &Sub{Name: name}
	for k := range m {
		if k != "params" && k != "steps" {
			return nil, srcErr("%s: unknown field %q. A workflow has params and steps.", name, k)
		}
	}
	if raw, ok := m["params"]; ok {
		list, ok := raw.([]any)
		if !ok {
			return nil, srcErr("%s: params is a list of names, for example [a, b: 1].", name)
		}
		for _, item := range list {
			switch x := item.(type) {
			case string:
				sub.Params = append(sub.Params, Param{Name: x})
			case map[string]any:
				if len(x) != 1 {
					return nil, srcErr("%s: each parameter with a default is a one-key map, name: default.", name)
				}
				for pn, dv := range x {
					t, err := compile(dv, name)
					if err != nil {
						return nil, err
					}
					sub.Params = append(sub.Params, Param{Name: pn, Default: t, HasDefault: true})
				}
			default:
				return nil, srcErr("%s: a parameter is a name, or name: default.", name)
			}
		}
	}
	steps, ok := m["steps"].([]any)
	if !ok {
		return nil, srcErr("%s: steps is required and is a list of steps.", name)
	}
	var err error
	if sub.Steps, err = parseSteps(name, steps); err != nil {
		return nil, err
	}
	return sub, nil
}

func nameStepTree(st *Step) {
	name := st.historyLabel()
	for i, c := range st.Switch {
		c.Body.historyName = generatedStepName(name, fmt.Sprintf("condition%d", i+1))
		nameStepTree(c.Body)
	}
	if st.Try != nil {
		st.Try.historyName = generatedStepName(name, "try")
		nameStepTree(st.Try)
	}
	if st.Except != nil {
		st.Except.historyName = generatedStepName(name, "except")
		nameStepTree(st.Except)
	}
}

func parseSteps(where string, list []any) ([]*Step, error) {
	if len(list) == 0 {
		return nil, srcErr("%s: a list of steps can't be empty.", where)
	}
	seen := map[string]bool{}
	var out []*Step
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok || len(m) != 1 {
			return nil, srcErr("%s: each step is a one-key map, step_name: {...}.", where)
		}
		for name, raw := range m {
			if seen[name] {
				return nil, srcErr("%s: step name %q is used twice. Step names in one list must be unique.", where, name)
			}
			seen[name] = true
			body, ok := raw.(map[string]any)
			if !ok {
				return nil, srcErr("%s, step %s: a step is a map with one of assign, call, switch, for, try, parallel, steps, return, raise or next.", where, name)
			}
			st, err := parseBody(name, where+", step "+name, body, nil)
			if err != nil {
				return nil, err
			}
			nameStepTree(st)
			out = append(out, st)
		}
	}
	return out, nil
}

var actionKeys = []string{"assign", "call", "steps", "switch", "for", "try", "parallel", "return", "raise"}

// parseBody reads the fields of a step. extra lists keys the caller
// handles itself (condition, except, retry).
func parseBody(name, where string, m map[string]any, extra map[string]bool) (*Step, error) {
	st := &Step{Name: name}
	var actions []string
	for _, k := range actionKeys {
		if _, ok := m[k]; ok {
			actions = append(actions, k)
		}
	}
	for k := range m {
		switch k {
		case "next", "args", "result":
		case "assign", "call", "steps", "switch", "for", "try", "parallel", "return", "raise":
		case "except", "retry":
			if _, ok := m["try"]; !ok {
				return nil, srcErr("%s: %s only goes with try.", where, k)
			}
		default:
			if !extra[k] {
				return nil, srcErr("%s: unknown field %q.", where, k)
			}
		}
	}
	if len(actions) > 1 {
		return nil, srcErr("%s: a step does one thing, but this one has %s. Split it into steps.", where, strings.Join(actions, " and "))
	}
	if len(actions) == 0 && m["next"] == nil && !extra["condition"] {
		return nil, srcErr("%s: the step does nothing. Give it assign, call, switch, for, try, parallel, steps, return, raise or next.", where)
	}
	isCall := len(actions) == 1 && actions[0] == "call"
	if _, ok := m["args"]; ok && !isCall {
		return nil, srcErr("%s: args only goes with call.", where)
	}
	if _, ok := m["result"]; ok && !isCall {
		return nil, srcErr("%s: result only goes with call.", where)
	}
	if n, ok := m["next"]; ok {
		s, ok := n.(string)
		if !ok || s == "" {
			return nil, srcErr("%s: next is the name of a step, or end.", where)
		}
		st.Next = s
	}
	if len(actions) == 0 {
		st.kind = "next"
		return st, nil
	}
	st.kind = actions[0]
	var err error
	switch st.kind {
	case "assign":
		err = parseAssign(st, where, m["assign"])
	case "call":
		err = parseCall(st, where, m)
	case "steps":
		list, ok := m["steps"].([]any)
		if !ok {
			return nil, srcErr("%s: steps is a list of steps.", where)
		}
		st.Steps, err = parseSteps(where, list)
	case "switch":
		err = parseSwitch(st, where, m["switch"])
	case "for":
		st.For, err = parseFor(where, m["for"])
	case "try":
		err = parseTry(st, where, m)
	case "parallel":
		st.Parallel, err = parseParallel(where, m["parallel"])
	case "return":
		st.Return, err = compile(m["return"], where)
	case "raise":
		st.Raise, err = compile(m["raise"], where)
	}
	return st, err
}

func parseAssign(st *Step, where string, raw any) error {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return srcErr("%s: assign is a list of name: value pairs.", where)
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok || len(m) != 1 {
			return srcErr("%s: each assign entry is a one-key map, name: value.", where)
		}
		for target, v := range m {
			n, err := parseExpr(target)
			if err != nil || !assignable(n) {
				return srcErr("%s: %q can't be assigned to. Use a variable name, like total or items[0].", where, target)
			}
			t, err := compile(v, where)
			if err != nil {
				return err
			}
			st.Assign = append(st.Assign, assignment{n, t})
		}
	}
	return nil
}

// assignable: a variable, with fields and indexes.
func assignable(n node) bool {
	switch x := n.(type) {
	case *dottedNode:
		return true
	case *accessNode:
		return assignable(x.x)
	}
	return false
}

func parseCall(st *Step, where string, m map[string]any) error {
	name, ok := m["call"].(string)
	if !ok || name == "" {
		return srcErr("%s: call is the name of a function or subworkflow.", where)
	}
	st.Call = name
	st.Result, _ = m["result"].(string)
	if _, ok := m["result"]; ok && st.Result == "" {
		return srcErr("%s: result is a variable name.", where)
	}
	st.Args = map[string]*tmpl{}
	if raw, ok := m["args"]; ok {
		args, ok := raw.(map[string]any)
		if !ok {
			return srcErr("%s: args is a map of name: value.", where)
		}
		for k, v := range args {
			t, err := compile(v, where)
			if err != nil {
				return err
			}
			st.Args[k] = t
		}
	}
	return nil
}

func parseSwitch(st *Step, where string, raw any) error {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return srcErr("%s: switch is a list of conditions.", where)
	}
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return srcErr("%s: each switch entry is a map with a condition and what to do.", where)
		}
		cw := fmt.Sprintf("%s, condition %d", where, i+1)
		cond, ok := m["condition"]
		if !ok {
			return srcErr("%s: a condition is missing.", cw)
		}
		t, err := compile(cond, cw)
		if err != nil {
			return err
		}
		body, err := parseBody("", cw, m, map[string]bool{"condition": true})
		if err != nil {
			return err
		}
		st.Switch = append(st.Switch, &Case{t, body})
	}
	return nil
}

func parseFor(where string, raw any) (*ForSpec, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, srcErr("%s: for is a map with value, in (or range) and steps.", where)
	}
	f := &ForSpec{}
	for k := range m {
		switch k {
		case "value", "index", "in", "range", "steps":
		default:
			return nil, srcErr("%s: unknown field %q in for.", where, k)
		}
	}
	var ok1, ok2 bool
	f.Value, ok1 = m["value"].(string)
	if !ok1 || f.Value == "" {
		return nil, srcErr("%s: for needs value, the name of the loop variable.", where)
	}
	f.Index, _ = m["index"].(string)
	in, hasIn := m["in"]
	rng, hasRange := m["range"]
	if hasIn == hasRange {
		return nil, srcErr("%s: for needs exactly one of in and range.", where)
	}
	var err error
	if hasIn {
		if f.In, err = compile(in, where); err != nil {
			return nil, err
		}
	} else {
		r, ok := rng.([]any)
		if !ok || len(r) != 2 {
			return nil, srcErr("%s: range is a list of two numbers: [from, to].", where)
		}
		if f.RangeFrom, err = compile(r[0], where); err != nil {
			return nil, err
		}
		if f.RangeTo, err = compile(r[1], where); err != nil {
			return nil, err
		}
	}
	steps, ok2 := m["steps"].([]any)
	if !ok2 {
		return nil, srcErr("%s: for needs steps.", where)
	}
	f.Steps, err = parseSteps(where+", for", steps)
	return f, err
}

func parseTry(st *Step, where string, m map[string]any) error {
	body, ok := m["try"].(map[string]any)
	if !ok {
		return srcErr("%s: try is a step: a map with call, steps or another action.", where)
	}
	var err error
	if st.Try, err = parseBody("", where+", try", body, nil); err != nil {
		return err
	}
	for k := range m {
		switch k {
		case "try", "except", "retry", "next":
		default:
			return srcErr("%s: a try step has try, except and retry. %q doesn't belong.", where, k)
		}
	}
	if raw, ok := m["retry"]; ok {
		if st.Retry, err = compile(raw, where); err != nil {
			return err
		}
	}
	if raw, ok := m["except"]; ok {
		ex, ok := raw.(map[string]any)
		if !ok {
			return srcErr("%s: except is a map with as and steps.", where)
		}
		rest := map[string]any{}
		for k, v := range ex {
			if k == "as" {
				if st.ExceptVar, ok = v.(string); !ok || st.ExceptVar == "" {
					return srcErr("%s: except.as is a variable name.", where)
				}
				continue
			}
			rest[k] = v
		}
		if st.Except, err = parseBody("", where+", except", rest, nil); err != nil {
			return err
		}
	}
	if st.Retry == nil && st.Except == nil {
		return srcErr("%s: a try step needs except or retry.", where)
	}
	return nil
}

func parseParallel(where string, raw any) (*ParallelSpec, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, srcErr("%s: parallel is a map with branches or for.", where)
	}
	p := &ParallelSpec{Limit: 20}
	for k, v := range m {
		switch k {
		case "shared":
			list, ok := v.([]any)
			if !ok {
				return nil, srcErr("%s: shared is a list of variable names.", where)
			}
			for _, e := range list {
				s, ok := e.(string)
				if !ok {
					return nil, srcErr("%s: shared is a list of variable names.", where)
				}
				p.Shared = append(p.Shared, s)
			}
		case "concurrency_limit":
			n, ok := v.(int64)
			if !ok || n < 1 {
				return nil, srcErr("%s: concurrency_limit is a whole number of at least 1.", where)
			}
			p.Limit = int(n)
		case "exception_policy":
			switch v {
			case "continueAll":
				p.ContinueAll = true
			case "unhandled":
			default:
				return nil, srcErr("%s: exception_policy is unhandled or continueAll.", where)
			}
		case "branches", "for":
		default:
			return nil, srcErr("%s: unknown field %q in parallel.", where, k)
		}
	}
	_, hasB := m["branches"]
	_, hasF := m["for"]
	if hasB == hasF {
		return nil, srcErr("%s: parallel needs exactly one of branches and for.", where)
	}
	var err error
	if hasF {
		p.For, err = parseFor(where+", parallel", m["for"])
		return p, err
	}
	list, ok := m["branches"].([]any)
	if !ok || len(list) == 0 {
		return nil, srcErr("%s: branches is a list of named branches.", where)
	}
	seen := map[string]bool{}
	for _, item := range list {
		bm, ok := item.(map[string]any)
		if !ok || len(bm) != 1 {
			return nil, srcErr("%s: each branch is a one-key map, branch_name: {steps: [...]}.", where)
		}
		for name, raw := range bm {
			if seen[name] {
				return nil, srcErr("%s: branch name %q is used twice.", where, name)
			}
			seen[name] = true
			body, ok := raw.(map[string]any)
			if !ok {
				return nil, srcErr("%s: branch %s is a map with steps.", where, name)
			}
			for k := range body {
				if k != "steps" {
					return nil, srcErr("%s: branch %s has only steps. %q doesn't belong.", where, name, k)
				}
			}
			steps, ok := body["steps"].([]any)
			if !ok {
				return nil, srcErr("%s: branch %s needs steps.", where, name)
			}
			ss, err := parseSteps(where+", branch "+name, steps)
			if err != nil {
				return nil, err
			}
			p.Branches = append(p.Branches, &Step{Name: name, Steps: ss, kind: "steps"})
		}
	}
	return p, nil
}

// compile reads a value from the source: strings that are ${...} become
// expressions, lists and maps are read inside.
func compile(v any, where string) (*tmpl, error) {
	switch x := v.(type) {
	case string:
		if strings.HasPrefix(x, "${") {
			if !strings.HasSuffix(x, "}") {
				return nil, srcErr("%s: the expression %q has no closing }.", where, x)
			}
			src := x[2 : len(x)-1]
			n, err := parseExpr(src)
			if err != nil {
				return nil, srcErr("%s: the expression %q is wrong: %s.", where, x, err)
			}
			return &tmpl{kind: 'e', expr: n}, nil
		}
		if strings.Contains(x, "${") {
			return nil, srcErr("%s: %q has an expression inside text. An expression must be the whole value, so build the text with +, for example ${\"Hello \" + name}.", where, x)
		}
	case []any:
		t := &tmpl{kind: 'a'}
		for _, e := range x {
			c, err := compile(e, where)
			if err != nil {
				return nil, err
			}
			t.list = append(t.list, c)
		}
		return t, nil
	case map[string]any:
		t := &tmpl{kind: 'm', m: map[string]*tmpl{}}
		for k, e := range x {
			c, err := compile(e, where)
			if err != nil {
				return nil, err
			}
			t.m[k] = c
		}
		return t, nil
	}
	return &tmpl{kind: 'l', lit: v}, nil
}

// ---- checks ----

// check verifies a subworkflow: jump targets exist and the functions it
// calls are known.
func (p *Program) check(sub *Sub) error {
	return p.checkSteps(sub.Name, sub.Steps, nil)
}

func (p *Program) checkSteps(where string, steps []*Step, outer [][]*Step) error {
	scope := append(outer, steps)
	for _, st := range steps {
		if err := p.checkStep(where, st, scope); err != nil {
			return err
		}
	}
	return nil
}

func visible(scope [][]*Step, name string) bool {
	switch name {
	case "end", "break", "continue":
		return true
	}
	for _, l := range scope {
		for _, s := range l {
			if s.Name == name {
				return true
			}
		}
	}
	return false
}

func (p *Program) checkStep(where string, st *Step, scope [][]*Step) error {
	here := where + ", step " + st.Name
	if st.Name == "" {
		here = where
	}
	if st.Next != "" && !visible(scope, st.Next) {
		return srcErr("%s: next goes to %q, but no step has that name.", here, st.Next)
	}
	check := func(ts ...*tmpl) error {
		for _, t := range ts {
			if err := p.checkTmpl(here, t); err != nil {
				return err
			}
		}
		return nil
	}
	for _, a := range st.Assign {
		if err := check(a.value); err != nil {
			return err
		}
	}
	if st.Call != "" {
		if _, isSub := p.Subs[st.Call]; !isSub && !isStdlib(st.Call) && !strings.HasPrefix(st.Call, "googleapis.") {
			return srcErr("%s: the function %q doesn't exist. Call a subworkflow, a standard library function or a googleapis connector.", here, st.Call)
		}
		for _, t := range st.Args {
			if err := check(t); err != nil {
				return err
			}
		}
	}
	if err := check(st.Return, st.Raise, st.Retry); err != nil {
		return err
	}
	if st.Steps != nil {
		if err := p.checkSteps(where, st.Steps, scope); err != nil {
			return err
		}
	}
	for _, c := range st.Switch {
		if err := check(c.Condition); err != nil {
			return err
		}
		if err := p.checkStep(where, c.Body, scope); err != nil {
			return err
		}
	}
	if st.For != nil {
		if err := p.checkFor(here, st.For, scope); err != nil {
			return err
		}
	}
	if st.Try != nil {
		if err := p.checkStep(where, st.Try, scope); err != nil {
			return err
		}
	}
	if st.Except != nil {
		if err := p.checkStep(where, st.Except, scope); err != nil {
			return err
		}
	}
	if pl := st.Parallel; pl != nil {
		if pl.For != nil {
			return p.checkFor(here, pl.For, scope)
		}
		for _, b := range pl.Branches {
			// A branch's steps can't jump out of it.
			if err := p.checkSteps(where+", branch "+b.Name, b.Steps, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Program) checkFor(here string, f *ForSpec, scope [][]*Step) error {
	for _, t := range []*tmpl{f.In, f.RangeFrom, f.RangeTo} {
		if err := p.checkTmpl(here, t); err != nil {
			return err
		}
	}
	return p.checkSteps(here, f.Steps, scope)
}

func (p *Program) checkTmpl(where string, t *tmpl) error {
	if t == nil {
		return nil
	}
	switch t.kind {
	case 'e':
		var names []string
		callNames(t.expr, &names)
		for _, n := range names {
			if n != "default" && !isStdlib(n) {
				return srcErr("%s: the function %q doesn't exist in an expression.", where, n)
			}
		}
	case 'a':
		for _, e := range t.list {
			if err := p.checkTmpl(where, e); err != nil {
				return err
			}
		}
	case 'm':
		for _, e := range t.m {
			if err := p.checkTmpl(where, e); err != nil {
				return err
			}
		}
	}
	return nil
}

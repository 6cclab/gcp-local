package workflows

// The step machine: runs a parsed program. It reads time, sleeps, HTTP and
// the connectors through Env, so tests step a clock and serve fake
// endpoints.

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxSteps = 100_000 // steps one execution may run, as Workflows limits
	maxDepth = 20      // nested subworkflow calls
)

// Env is what a running workflow reaches outside itself.
type Env struct {
	DetailedHistory bool
	Now             func() time.Time
	// Sleep waits d on the clock, or until ctx ends.
	Sleep func(ctx context.Context, d time.Duration) error
	HTTP  *http.Client
	// Vars are what sys.get_env reads.
	Vars map[string]string
	// Log takes sys.log: severity and a string or map payload.
	Log func(severity string, payload any)
	// CallLog, if set, hears about each call step's outcome.
	CallLog func(name string, args map[string]any, result any, err error)
	// Connect runs a googleapis.* connector; nil means none is emulated.
	Connect func(ctx context.Context, name string, args map[string]any) (any, error)
	// UUID makes uuid.generate's value.
	UUID func() string
	// CreateCallback makes a callback endpoint for events.create_callback_endpoint
	// and returns its URL; nil means callbacks aren't available.
	CreateCallback func(method string) (url string, err error)
	// AwaitCallback waits for a request on a callback's URL, up to timeout on
	// the clock, and returns it as events.await_callback does.
	AwaitCallback func(ctx context.Context, url string, timeout time.Duration) (any, error)
}

// CurrentStep is where a thread of the execution is.
type CurrentStep struct{ Routine, Step string }

// Machine runs one execution of a program.
type Machine struct {
	prog *Program
	env  *Env

	mu      sync.Mutex // guards shared variables and the threads' positions
	assign  sync.Mutex // makes an assign step in a parallel branch atomic
	threads map[*thread]bool
	steps   atomic.Int64

	hmu  sync.Mutex
	hist []*StepEntry
}

type thread struct{ routine, step string }

// NewMachine prepares an execution of prog.
func NewMachine(prog *Program, env *Env) *Machine {
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.Sleep == nil {
		env.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if env.HTTP == nil {
		env.HTTP = &http.Client{}
	}
	return &Machine{prog: prog, env: env, threads: map[*thread]bool{}}
}

// CurrentSteps is where the running threads are: one, or several inside a
// parallel step.
func (m *Machine) CurrentSteps() []CurrentStep {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []CurrentStep
	for t := range m.threads {
		out = append(out, CurrentStep{t.routine, t.step})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Routine+"/"+out[i].Step < out[j].Routine+"/"+out[j].Step
	})
	return out
}

// Run runs main with the execution's argument (nil when there is none) and
// returns its result. An error from the workflow is a *wfError; a stopped
// context's error comes back as it is.
func (m *Machine) Run(ctx context.Context, argument any) (any, error) {
	main := m.prog.Subs["main"]
	args := map[string]any{}
	if len(main.Params) == 1 && argument != nil {
		args[main.Params[0].Name] = argument
	}
	th := &thread{routine: "main"}
	m.mu.Lock()
	m.threads[th] = true
	m.mu.Unlock()
	f := &frame{m: m, ctx: ctx, th: th}
	res, err := f.callSub("main", args)
	m.mu.Lock()
	delete(m.threads, th)
	m.mu.Unlock()
	return res, err
}

// ---- scopes ----

type scope struct {
	vars   map[string]any
	parent *scope
	shared map[string]bool
}

// owner is the scope that holds name: the nearest one that doesn't share it.
func (s *scope) owner(name string) *scope {
	cur := s
	for cur.shared[name] && cur.parent != nil {
		cur = cur.parent
	}
	return cur
}

// visible copies the variables a branch starts with, leaving out the shared
// ones.
func (s *scope) visible(skip []string) map[string]any {
	out := map[string]any{}
	skipped := map[string]bool{}
	for _, n := range skip {
		skipped[n] = true
	}
	for cur := s; cur != nil; cur = cur.parent {
		for k, v := range cur.vars {
			if _, ok := out[k]; !ok && !skipped[k] && !cur.shared[k] {
				out[k] = copyVal(v)
			}
		}
	}
	return out
}

type frame struct {
	m       *Machine
	ctx     context.Context
	routine string
	depth   int
	sc      *scope
	th      *thread
	entry   *StepEntry
}

func (f *frame) lookupVar(name string) (any, bool) {
	o := f.sc.owner(name)
	if o == f.sc {
		v, ok := o.vars[name]
		return v, ok
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	v, ok := o.vars[name]
	return copyVal(v), ok
}

func (f *frame) builtinValue(name string) (any, bool) {
	if _, ok := f.m.prog.Subs[name]; ok {
		return funcRef(name), true
	}
	return builtinConst(name)
}

func (f *frame) callFunc(name string, args []any) (any, error) {
	def, ok := stdlib[name]
	if !ok {
		return nil, newErr("TypeError", "the function %s doesn't exist", name)
	}
	named := map[string]any{}
	for i, v := range args {
		if i >= len(def.params) {
			return nil, newErr("TypeError", "%s takes %d arguments, got %d", name, len(def.params), len(args))
		}
		named[def.params[i]] = v
	}
	return def.fn(f, named)
}

func (f *frame) setStep(name string) {
	f.m.mu.Lock()
	f.th.routine, f.th.step = f.routine, name
	f.m.mu.Unlock()
}

// ---- running steps ----

type ctlKind int

const (
	ctlNone ctlKind = iota
	ctlNext
	ctlReturn
)

// ctl is how a step ended: normally, with a jump, or with a return.
type ctl struct {
	kind   ctlKind
	target string
	val    any
}

// callSub runs a subworkflow with named arguments.
func (f *frame) callSub(name string, args map[string]any) (any, error) {
	sub := f.m.prog.Subs[name]
	if f.depth >= maxDepth {
		return nil, &wfError{val: map[string]any{"message": "RecursionError: subworkflows are nested more than 20 deep", "tags": []any{"RecursionError"}}}
	}
	child := &frame{m: f.m, ctx: f.ctx, routine: name, depth: f.depth + 1, th: f.th, entry: f.entry, sc: &scope{vars: map[string]any{}}}
	for k := range args {
		known := false
		for _, p := range sub.Params {
			known = known || p.Name == k
		}
		if !known {
			return nil, newErr("TypeError", "the subworkflow %s has no parameter %q", name, k)
		}
	}
	for _, p := range sub.Params {
		switch v, ok := args[p.Name]; {
		case ok && !(v == nil && p.HasDefault):
			child.sc.vars[p.Name] = copyVal(v)
		case p.HasDefault:
			dv, err := p.Default.eval(child)
			if err != nil {
				return nil, err
			}
			child.sc.vars[p.Name] = dv
		default:
			return nil, newErr("TypeError", "the subworkflow %s needs the argument %q", name, p.Name)
		}
	}
	prevRoutine, prevStep := f.th.routine, f.th.step
	f.m.mu.Lock()
	f.th.routine, f.th.step = name, ""
	f.m.mu.Unlock()
	c, err := child.runSteps(sub.Steps)
	f.m.mu.Lock()
	f.th.routine, f.th.step = prevRoutine, prevStep
	f.m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if c.kind == ctlReturn {
		return c.val, nil
	}
	if c.kind == ctlNext && c.target != "end" {
		return nil, newErr("ValueError", "next %s has nowhere to go: break and continue only work inside a for loop", c.target)
	}
	return nil, nil
}

func (f *frame) runSteps(steps []*Step) (ctl, error) {
	for i := 0; i < len(steps); {
		c, err := f.runStep(steps[i])
		if err != nil {
			return ctl{}, err
		}
		switch c.kind {
		case ctlNone:
			i++
		case ctlReturn:
			return c, nil
		case ctlNext:
			j := -1
			for k, s := range steps {
				if s.Name == c.target {
					j = k
				}
			}
			if j < 0 {
				return c, nil // a step further out, or end, break, continue
			}
			i = j
		}
	}
	return ctl{}, nil
}

func (f *frame) runStep(st *Step) (ctl, error) {
	if err := f.ctx.Err(); err != nil {
		return ctl{}, err
	}
	if f.m.steps.Add(1) > maxSteps {
		return ctl{}, newErr("ResourceLimitError", "the execution ran more than %d steps", maxSteps)
	}
	if st.Name != "" {
		f.setStep(st.Name)
	}
	c, err := f.traceEntry(st.historyLabel(), stepType(st), nil, func() (ctl, error) { return f.exec(st) })
	if err != nil {
		if we, ok := err.(*wfError); ok {
			seen := false
			for _, t := range we.trace {
				seen = seen || t.depth == f.depth
			}
			if !seen {
				we.trace = append(we.trace, traceElem{f.depth, f.routine, f.th.step})
			}
		}
		return ctl{}, err
	}
	if c.kind == ctlNone && st.Next != "" {
		c = ctl{kind: ctlNext, target: st.Next}
	}
	return c, nil
}

func (f *frame) exec(st *Step) (ctl, error) {
	switch st.kind {
	case "assign":
		if f.sc.parent != nil {
			f.m.assign.Lock()
			defer f.m.assign.Unlock()
		}
		for _, a := range st.Assign {
			v, err := a.value.eval(f)
			if err != nil {
				return ctl{}, err
			}
			if err := f.assign(a.target, v); err != nil {
				return ctl{}, err
			}
		}
	case "call":
		args := map[string]any{}
		for k, t := range st.Args {
			v, err := t.eval(f)
			if err != nil {
				return ctl{}, err
			}
			args[k] = v
		}
		res, err := f.callNamed(st.Call, args)
		if f.m.env.CallLog != nil {
			f.m.env.CallLog(st.Call, args, res, err)
		}
		if err != nil {
			return ctl{}, err
		}
		if st.Result != "" {
			if err := f.setVar(st.Result, res); err != nil {
				return ctl{}, err
			}
		}
	case "steps":
		return f.runSteps(st.Steps)
	case "switch":
		for _, c := range st.Switch {
			matched := false
			result, err := f.traceEntry(st.historyLabel(), "STEP_CONDITION", nil, func() (ctl, error) {
				v, err := c.Condition.eval(f)
				if err != nil {
					return ctl{}, err
				}
				b, ok := v.(bool)
				if !ok {
					return ctl{}, newErr("TypeError", "a switch condition must be true or false, got a %s", typeName(v))
				}
				matched = b
				if matched {
					return f.runStep(c.Body)
				}
				return ctl{}, nil
			})
			if matched || err != nil {
				return result, err
			}
		}
	case "for":
		return f.runFor(st)
	case "try":
		return f.runTry(st)
	case "parallel":
		return f.runParallel(st)
	case "return":
		v, err := st.Return.eval(f)
		return ctl{kind: ctlReturn, val: v}, err
	case "raise":
		v, err := st.Raise.eval(f)
		if err != nil {
			return ctl{}, err
		}
		switch v.(type) {
		case string, map[string]any:
		default:
			return ctl{}, newErr("TypeError", "raise takes a string or a map, got a %s", typeName(v))
		}
		return ctl{}, &wfError{val: copyVal(v)}
	}
	return ctl{}, nil
}

func (f *frame) callNamed(name string, args map[string]any) (any, error) {
	if _, ok := f.m.prog.Subs[name]; ok {
		return f.callSub(name, args)
	}
	if def, ok := stdlib[name]; ok {
		return def.fn(f, args)
	}
	if strings.HasPrefix(name, "googleapis.") {
		if f.m.env.Connect == nil {
			return nil, notEmulated(name)
		}
		res, err := f.m.env.Connect(f.ctx, name, args)
		if err != nil {
			if _, ok := err.(*wfError); !ok && f.ctx.Err() == nil {
				return nil, newErr("ConnectionError", "%s", err)
			}
		}
		return res, err
	}
	return nil, newErr("TypeError", "the function %s doesn't exist", name)
}

// callRef calls a function used as a value: a retry predicate.
func (f *frame) callRef(r funcRef, args ...any) (any, error) {
	if isStdlib(string(r)) {
		return f.callFunc(string(r), args)
	}
	sub := f.m.prog.Subs[string(r)]
	if sub == nil {
		return nil, newErr("TypeError", "the function %s doesn't exist", r)
	}
	named := map[string]any{}
	for i, v := range args {
		if i < len(sub.Params) {
			named[sub.Params[i].Name] = v
		}
	}
	return f.callSub(string(r), named)
}

// ---- assignment ----

type pathElem struct {
	field string
	idx   any
	isIdx bool
}

func (f *frame) assignPath(target node) (string, []pathElem, error) {
	switch x := target.(type) {
	case *dottedNode:
		path := make([]pathElem, 0, len(x.parts)-1)
		for _, p := range x.parts[1:] {
			path = append(path, pathElem{field: p})
		}
		return x.parts[0], path, nil
	case *accessNode:
		root, path, err := f.assignPath(x.x)
		if err != nil {
			return "", nil, err
		}
		if x.idx == nil {
			return root, append(path, pathElem{field: x.field}), nil
		}
		i, err := evalNode(f, x.idx)
		if err != nil {
			return "", nil, err
		}
		return root, append(path, pathElem{idx: i, isIdx: true}), nil
	}
	return "", nil, newErr("TypeError", "can't assign to this")
}

func (f *frame) assign(target node, v any) error {
	root, path, err := f.assignPath(target)
	if err != nil {
		return err
	}
	return f.store(root, path, v)
}

func (f *frame) setVar(name string, v any) error { return f.store(name, nil, v) }

func (f *frame) store(root string, path []pathElem, v any) error {
	o := f.sc.owner(root)
	if o != f.sc {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
	}
	v = copyVal(v)
	if len(path) == 0 {
		o.vars[root] = v
		return nil
	}
	cur, ok := o.vars[root]
	if !ok {
		return newErr("KeyError", "variable %q isn't defined", root)
	}
	for _, p := range path[:len(path)-1] {
		var err error
		if cur, err = step(cur, p); err != nil {
			return err
		}
	}
	last := path[len(path)-1]
	switch c := cur.(type) {
	case map[string]any:
		k := last.field
		if last.isIdx {
			s, ok := last.idx.(string)
			if !ok {
				return newErr("TypeError", "a map key must be a string, got a %s", typeName(last.idx))
			}
			k = s
		}
		c[k] = v
	case []any:
		n, ok := last.idx.(int64)
		if !last.isIdx || !ok {
			return newErr("TypeError", "a list index must be an int")
		}
		if n < 0 || n >= int64(len(c)) {
			return newErr("IndexError", "list index out of range: %d", n)
		}
		c[n] = v
	default:
		return newErr("TypeError", "can't assign into a %s", typeName(cur))
	}
	return nil
}

func step(cur any, p pathElem) (any, error) {
	if p.isIdx {
		return index(cur, p.idx)
	}
	return field(cur, p.field)
}

// ---- for ----

func (f *frame) loopItems(fs *ForSpec) (n int64, item func(i int64) any, err error) {
	if fs.In != nil {
		v, err := fs.In.eval(f)
		if err != nil {
			return 0, nil, err
		}
		switch x := v.(type) {
		case []any:
			return int64(len(x)), func(i int64) any { return x[i] }, nil
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return int64(len(keys)), func(i int64) any { return keys[i] }, nil
		}
		return 0, nil, newErr("TypeError", "for ... in needs a list or a map, got a %s", typeName(v))
	}
	from, err := fs.RangeFrom.eval(f)
	if err != nil {
		return 0, nil, err
	}
	to, err := fs.RangeTo.eval(f)
	if err != nil {
		return 0, nil, err
	}
	a, ok1 := from.(int64)
	b, ok2 := to.(int64)
	if !ok1 || !ok2 {
		return 0, nil, newErr("TypeError", "a range takes two ints, got a %s and a %s", typeName(from), typeName(to))
	}
	if b < a {
		return 0, func(int64) any { return nil }, nil
	}
	return b - a + 1, func(i int64) any { return a + i }, nil
}

func (f *frame) runFor(st *Step) (ctl, error) {
	fs := st.For
	n, item, err := f.loopItems(fs)
	if err != nil {
		return ctl{}, err
	}
	for i := int64(0); i < n; i++ {
		f.setVar(fs.Value, item(i))
		if fs.Index != "" {
			f.setVar(fs.Index, i)
		}
		metadata := map[string]string{"progressType": "PROGRESS_TYPE_FOR", "progressNumber": strconv.FormatInt(i+1, 10)}
		if f.m.env.DetailedHistory {
			metadata["expectedIteration"] = strconv.FormatInt(n, 10)
		}
		c, err := f.traceEntry(st.historyLabel(), "STEP_FOR_ITERATION", metadata, func() (ctl, error) { return f.runSteps(fs.Steps) })
		if err != nil {
			return ctl{}, err
		}
		if c.kind == ctlNext {
			switch c.target {
			case "break":
				return ctl{}, nil
			case "continue":
				continue
			}
		}
		if c.kind != ctlNone {
			return c, nil
		}
	}
	return ctl{}, nil
}

// ---- try ----

type retryPolicy struct {
	predicate  funcRef
	max        int64
	initial    float64
	maxDelay   float64
	multiplier float64
}

func readPolicy(v any) (*retryPolicy, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, newErr("TypeError", "retry takes a policy such as ${http.default_retry} or a map with predicate, max_retries and backoff")
	}
	p := &retryPolicy{max: 5, initial: 1, maxDelay: 60, multiplier: 2}
	switch pr := m["predicate"].(type) {
	case funcRef:
		p.predicate = pr
	case nil:
	default:
		return nil, newErr("TypeError", "the retry predicate must be a function, such as ${http.default_retry_predicate}")
	}
	if n, ok := m["max_retries"].(int64); ok {
		p.max = n
	}
	if b, ok := m["backoff"].(map[string]any); ok {
		for k, dst := range map[string]*float64{"initial_delay": &p.initial, "max_delay": &p.maxDelay, "multiplier": &p.multiplier} {
			if x, ok := b[k]; ok {
				if !isNumber(x) {
					return nil, newErr("TypeError", "backoff.%s must be a number", k)
				}
				*dst = toFloat(x)
			}
		}
	}
	return p, nil
}

func (p *retryPolicy) delay(attempt int64) time.Duration {
	d := p.initial * math.Pow(p.multiplier, float64(attempt))
	d = math.Min(d, p.maxDelay)
	return time.Duration(d * float64(time.Second))
}

func (f *frame) runTry(st *Step) (ctl, error) {
	var policy *retryPolicy
	for attempt := int64(0); ; attempt++ {
		c, err := f.traceEntry(st.historyLabel(), "STEP_TRY", nil, func() (ctl, error) { return f.runStep(st.Try) })
		we, ok := err.(*wfError)
		if err == nil || !ok {
			return c, err
		}
		if st.Retry != nil {
			if policy == nil {
				v, err := st.Retry.eval(f)
				if err != nil {
					return ctl{}, err
				}
				if policy, err = readPolicy(v); err != nil {
					return ctl{}, err
				}
			}
			if attempt < policy.max {
				retry := true
				if policy.predicate != "" {
					v, perr := f.callRef(policy.predicate, copyVal(we.val))
					if perr != nil {
						return ctl{}, perr
					}
					retry, _ = v.(bool)
				}
				if retry {
					if err := f.m.env.Sleep(f.ctx, policy.delay(attempt)); err != nil {
						return ctl{}, err
					}
					continue
				}
			}
		}
		if st.Except == nil {
			return ctl{}, err
		}
		if st.ExceptVar != "" {
			f.setVar(st.ExceptVar, we.val)
		}
		return f.traceEntry(st.historyLabel(), "STEP_EXCEPT", nil, func() (ctl, error) { return f.runStep(st.Except) })
	}
}

// ---- parallel ----

func (f *frame) branch(ctx context.Context, shared []string) *frame {
	sh := map[string]bool{}
	for _, n := range shared {
		sh[n] = true
	}
	th := &thread{routine: f.routine}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	f.m.threads[th] = true
	delete(f.m.threads, f.th)
	return &frame{m: f.m, ctx: ctx, routine: f.routine, depth: f.depth, th: th, entry: f.entry,
		sc: &scope{vars: f.sc.visible(shared), parent: f.sc, shared: sh}}
}

func (f *frame) runParallel(st *Step) (ctl, error) {
	p := st.Parallel
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	failures := map[int]*wfError{}
	record := func(idx int, err error) {
		we, ok := err.(*wfError)
		if !ok {
			return // a sibling's failure cancelled this branch
		}
		mu.Lock()
		defer mu.Unlock()
		failures[idx] = we
		if !p.ContinueAll {
			cancel()
		}
	}
	sem := make(chan struct{}, p.Limit)
	parentTh := f.th
	var children []*frame
	launch := func(idx int, child *frame, steps []*Step) {
		children = append(children, child)
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			kind, progress := "STEP_PARALLEL_BRANCH_ENTRY", "PROGRESS_TYPE_PARALLEL_BRANCH"
			if p.For != nil {
				kind, progress = "STEP_FOR_ITERATION", "PROGRESS_TYPE_PARALLEL_FOR"
			}
			meta := map[string]string{"threadId": strconv.Itoa(idx + 1), "progressType": progress, "progressNumber": strconv.Itoa(idx + 1)}
			if _, err := child.traceEntry(st.historyLabel(), kind, meta, func() (ctl, error) { return child.runSteps(steps) }); err != nil {
				record(idx, err)
			}
		}()
	}
	var err error
	if p.For != nil {
		var n int64
		var item func(int64) any
		if n, item, err = f.loopItems(p.For); err == nil {
			for i := int64(0); i < n; i++ {
				child := f.branch(ctx, p.Shared)
				child.sc.vars[p.For.Value] = copyVal(item(i))
				if p.For.Index != "" {
					child.sc.vars[p.For.Index] = i
				}
				launch(int(i), child, p.For.Steps)
			}
		}
	} else {
		for i, b := range p.Branches {
			launch(i, f.branch(ctx, p.Shared), b.Steps)
		}
	}
	wg.Wait()
	f.m.mu.Lock()
	for _, c := range children {
		delete(f.m.threads, c.th)
	}
	f.m.threads[parentTh] = true
	f.m.mu.Unlock()
	if err != nil {
		return ctl{}, err
	}
	if len(failures) > 0 {
		return ctl{}, parallelError(failures)
	}
	return ctl{}, f.ctx.Err()
}

// parallelError is what a parallel step raises when branches fail: a
// ParallelNestedError whose errors are the branches' errors, in branch order.
// The shape is a guess; Google's reference doesn't document it.
func parallelError(failures map[int]*wfError) *wfError {
	idx := make([]int, 0, len(failures))
	for i := range failures {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	errs := make([]any, 0, len(idx))
	for _, i := range idx {
		errs = append(errs, copyVal(failures[i].val))
	}
	return &wfError{val: map[string]any{
		"message": "ParallelNestedError: " + strconv.Itoa(len(errs)) + " parallel branch(es) or iteration(s) raised an error",
		"tags":    []any{"ParallelNestedError"},
		"errors":  errs,
	}}
}

package workflows

// Expressions: ${...} in a workflow's source. parseExpr turns the text
// between the braces into a tree; eval runs it against an evalCtx.

import (
	"fmt"
	"math"
	"strings"
	"unicode"
)

// node is an expression tree node.
type node interface{}

type (
	litNode    struct{ v any }
	dottedNode struct{ parts []string } // a, a.b, http.default_retry
	accessNode struct {                 // x[idx] or x.field
		x     node
		field string
		idx   node
	}
	listNode struct{ items []node }
	mapNode  struct {
		keys []string
		vals []node
	}
	callNode struct {
		name string
		args []node
	}
	unaryNode struct {
		op string
		x  node
	}
	binaryNode struct {
		op   string
		l, r node
	}
)

// evalCtx is what an expression reads from its surroundings.
type evalCtx interface {
	lookupVar(name string) (any, bool)
	// builtinValue resolves a name that isn't a variable: a subworkflow, a
	// retry predicate or policy.
	builtinValue(name string) (any, bool)
	callFunc(name string, args []any) (any, error)
}

// ---- lexer ----

type token struct {
	kind string // num, str, id, op, end
	text string
	val  any
}

func lex(s string) ([]token, error) {
	var out []token
	rs := []rune(s)
	for i := 0; i < len(rs); {
		c := rs[i]
		switch {
		case unicode.IsSpace(c):
			i++
		case unicode.IsDigit(c):
			j := i
			for j < len(rs) && unicode.IsDigit(rs[j]) {
				j++
			}
			if j+1 < len(rs) && rs[j] == '.' && unicode.IsDigit(rs[j+1]) {
				j++
				for j < len(rs) && unicode.IsDigit(rs[j]) {
					j++
				}
			}
			if j < len(rs) && (rs[j] == 'e' || rs[j] == 'E') {
				k := j + 1
				if k < len(rs) && (rs[k] == '+' || rs[k] == '-') {
					k++
				}
				if k < len(rs) && unicode.IsDigit(rs[k]) {
					for k < len(rs) && unicode.IsDigit(rs[k]) {
						k++
					}
					j = k
				}
			}
			out = append(out, token{kind: "num", text: string(rs[i:j]), val: parseNumber(string(rs[i:j]))})
			i = j
		case unicode.IsLetter(c) || c == '_':
			j := i
			for j < len(rs) && (unicode.IsLetter(rs[j]) || unicode.IsDigit(rs[j]) || rs[j] == '_') {
				j++
			}
			out = append(out, token{kind: "id", text: string(rs[i:j])})
			i = j
		case c == '"' || c == '\'':
			var b strings.Builder
			j := i + 1
			closed := false
			for j < len(rs) {
				if rs[j] == '\\' && j+1 < len(rs) {
					switch rs[j+1] {
					case 'n':
						b.WriteRune('\n')
					case 't':
						b.WriteRune('\t')
					case 'r':
						b.WriteRune('\r')
					default:
						b.WriteRune(rs[j+1])
					}
					j += 2
					continue
				}
				if rs[j] == c {
					closed = true
					j++
					break
				}
				b.WriteRune(rs[j])
				j++
			}
			if !closed {
				return nil, fmt.Errorf("the string starting at position %d isn't closed", i+1)
			}
			out = append(out, token{kind: "str", text: b.String(), val: b.String()})
			i = j
		default:
			two := ""
			if i+1 < len(rs) {
				two = string(rs[i : i+2])
			}
			switch two {
			case "==", "!=", "<=", ">=", "//":
				out = append(out, token{kind: "op", text: two})
				i += 2
				continue
			}
			if strings.ContainsRune("()[]{},.:+-*/%<>", c) {
				out = append(out, token{kind: "op", text: string(c)})
				i++
				continue
			}
			return nil, fmt.Errorf("unexpected character %q at position %d", c, i+1)
		}
	}
	return append(out, token{kind: "end"}), nil
}

// ---- parser ----

type parser struct {
	toks []token
	pos  int
}

func parseExpr(s string) (node, error) {
	toks, err := lex(s)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != "end" {
		return nil, fmt.Errorf("unexpected %q", t.text)
	}
	return n, nil
}

func (p *parser) peek() token { return p.toks[p.pos] }
func (p *parser) next() token { t := p.toks[p.pos]; p.pos++; return t }
func (p *parser) isOp(s string) bool {
	t := p.peek()
	return t.kind == "op" && t.text == s
}
func (p *parser) isWord(s string) bool {
	t := p.peek()
	return t.kind == "id" && t.text == s
}

func (p *parser) or() (node, error) {
	l, err := p.and()
	for err == nil && p.isWord("or") {
		p.next()
		var r node
		if r, err = p.and(); err == nil {
			l = &binaryNode{"or", l, r}
		}
	}
	return l, err
}

func (p *parser) and() (node, error) {
	l, err := p.not()
	for err == nil && p.isWord("and") {
		p.next()
		var r node
		if r, err = p.not(); err == nil {
			l = &binaryNode{"and", l, r}
		}
	}
	return l, err
}

func (p *parser) not() (node, error) {
	if p.isWord("not") {
		p.next()
		x, err := p.not()
		return &unaryNode{"not", x}, err
	}
	return p.cmp()
}

func (p *parser) cmp() (node, error) {
	l, err := p.add()
	for err == nil {
		t := p.peek()
		op := ""
		switch {
		case t.kind == "op" && (t.text == "==" || t.text == "!=" || t.text == "<" || t.text == ">" || t.text == "<=" || t.text == ">="):
			op = t.text
			p.next()
		case t.kind == "id" && t.text == "in":
			op = "in"
			p.next()
		case t.kind == "id" && t.text == "not" && p.toks[p.pos+1].kind == "id" && p.toks[p.pos+1].text == "in":
			op = "not in"
			p.pos += 2
		default:
			return l, nil
		}
		var r node
		if r, err = p.add(); err == nil {
			l = &binaryNode{op, l, r}
		}
	}
	return l, err
}

func (p *parser) add() (node, error) {
	l, err := p.mul()
	for err == nil && (p.isOp("+") || p.isOp("-")) {
		op := p.next().text
		var r node
		if r, err = p.mul(); err == nil {
			l = &binaryNode{op, l, r}
		}
	}
	return l, err
}

func (p *parser) mul() (node, error) {
	l, err := p.unary()
	for err == nil && (p.isOp("*") || p.isOp("/") || p.isOp("//") || p.isOp("%")) {
		op := p.next().text
		var r node
		if r, err = p.unary(); err == nil {
			l = &binaryNode{op, l, r}
		}
	}
	return l, err
}

func (p *parser) unary() (node, error) {
	if p.isOp("-") {
		p.next()
		x, err := p.unary()
		return &unaryNode{"-", x}, err
	}
	return p.postfix()
}

func (p *parser) postfix() (node, error) {
	x, err := p.primary()
	for err == nil {
		switch {
		case p.isOp("["):
			p.next()
			var idx node
			if idx, err = p.or(); err != nil {
				return nil, err
			}
			if !p.isOp("]") {
				return nil, fmt.Errorf("expected ] after the index")
			}
			p.next()
			x = &accessNode{x: x, idx: idx}
		case p.isOp(".") && p.toks[p.pos+1].kind == "id":
			p.next()
			x = &accessNode{x: x, field: p.next().text}
		default:
			return x, nil
		}
	}
	return nil, err
}

func (p *parser) primary() (node, error) {
	t := p.next()
	switch t.kind {
	case "num", "str":
		return &litNode{t.val}, nil
	case "op":
		if t.text == "[" {
			var items []node
			for !p.isOp("]") {
				e, err := p.or()
				if err != nil {
					return nil, err
				}
				items = append(items, e)
				if p.isOp(",") {
					p.next()
				} else if !p.isOp("]") {
					return nil, fmt.Errorf("expected , or ] in the list")
				}
			}
			p.next()
			return &listNode{items}, nil
		}
		if t.text == "{" {
			m := &mapNode{}
			for !p.isOp("}") {
				k := p.next()
				if k.kind != "str" && k.kind != "id" {
					return nil, fmt.Errorf("a map key is a string, got %q", k.text)
				}
				if !p.isOp(":") {
					return nil, fmt.Errorf("expected : after the map key %q", k.text)
				}
				p.next()
				v, err := p.or()
				if err != nil {
					return nil, err
				}
				m.keys, m.vals = append(m.keys, k.text), append(m.vals, v)
				if p.isOp(",") {
					p.next()
				} else if !p.isOp("}") {
					return nil, fmt.Errorf("expected , or } in the map")
				}
			}
			p.next()
			return m, nil
		}
		if t.text == "(" {
			n, err := p.or()
			if err != nil {
				return nil, err
			}
			if !p.isOp(")") {
				return nil, fmt.Errorf("expected ) to close the parenthesis")
			}
			p.next()
			return n, nil
		}
	case "id":
		switch t.text {
		case "true":
			return &litNode{true}, nil
		case "false":
			return &litNode{false}, nil
		case "null":
			return &litNode{nil}, nil
		case "and", "or", "not", "in":
			return nil, fmt.Errorf("unexpected %q", t.text)
		}
		parts := []string{t.text}
		// A dotted name; the dots stop at the first one that isn't followed
		// by a name, and at the first [.
		for p.isOp(".") && p.toks[p.pos+1].kind == "id" {
			p.next()
			parts = append(parts, p.next().text)
		}
		if p.isOp("(") {
			p.next()
			var args []node
			for !p.isOp(")") {
				a, err := p.or()
				if err != nil {
					return nil, err
				}
				args = append(args, a)
				if p.isOp(",") {
					p.next()
				} else if !p.isOp(")") {
					return nil, fmt.Errorf("expected , or ) in the arguments of %s", strings.Join(parts, "."))
				}
			}
			p.next()
			return &callNode{strings.Join(parts, "."), args}, nil
		}
		return &dottedNode{parts}, nil
	case "end":
		return nil, fmt.Errorf("the expression ends too early")
	}
	return nil, fmt.Errorf("unexpected %q", t.text)
}

// callNames lists the functions an expression calls.
func callNames(n node, out *[]string) {
	switch x := n.(type) {
	case *callNode:
		*out = append(*out, x.name)
		for _, a := range x.args {
			callNames(a, out)
		}
	case *listNode:
		for _, e := range x.items {
			callNames(e, out)
		}
	case *mapNode:
		for _, e := range x.vals {
			callNames(e, out)
		}
	case *accessNode:
		callNames(x.x, out)
		if x.idx != nil {
			callNames(x.idx, out)
		}
	case *unaryNode:
		callNames(x.x, out)
	case *binaryNode:
		callNames(x.l, out)
		callNames(x.r, out)
	}
}

// ---- evaluation ----

func evalNode(c evalCtx, n node) (any, error) {
	switch x := n.(type) {
	case *litNode:
		return x.v, nil
	case *dottedNode:
		return evalDotted(c, x.parts)
	case *accessNode:
		base, err := evalNode(c, x.x)
		if err != nil {
			return nil, err
		}
		if x.idx == nil {
			return field(base, x.field)
		}
		i, err := evalNode(c, x.idx)
		if err != nil {
			return nil, err
		}
		return index(base, i)
	case *callNode:
		return evalCall(c, x)
	case *listNode:
		out := make([]any, len(x.items))
		for i, e := range x.items {
			v, err := evalNode(c, e)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	case *mapNode:
		out := make(map[string]any, len(x.keys))
		for i, k := range x.keys {
			v, err := evalNode(c, x.vals[i])
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
		return out, nil
	case *unaryNode:
		v, err := evalNode(c, x.x)
		if err != nil {
			return nil, err
		}
		if x.op == "not" {
			b, ok := v.(bool)
			if !ok {
				return nil, newErr("TypeError", "not needs a bool, got a %s", typeName(v))
			}
			return !b, nil
		}
		switch n := v.(type) {
		case int64:
			return -n, nil
		case float64:
			return -n, nil
		}
		return nil, newErr("TypeError", "can't negate a %s", typeName(v))
	case *binaryNode:
		return evalBinary(c, x)
	}
	return nil, newErr("TypeError", "unknown expression")
}

func evalDotted(c evalCtx, parts []string) (any, error) {
	if v, ok := c.lookupVar(parts[0]); ok {
		return walk(v, parts[1:])
	}
	for n := len(parts); n >= 1; n-- {
		if v, ok := c.builtinValue(strings.Join(parts[:n], ".")); ok {
			return walk(v, parts[n:])
		}
	}
	return nil, newErr("KeyError", "variable %q isn't defined", parts[0])
}

func walk(v any, fields []string) (any, error) {
	for _, f := range fields {
		var err error
		if v, err = field(v, f); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func field(v any, name string) (any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, newErr("TypeError", "can't read %q of a %s: only maps have fields", name, typeName(v))
	}
	r, ok := m[name]
	if !ok {
		return nil, newErr("KeyError", "key not found: %s", name)
	}
	return r, nil
}

func index(v, i any) (any, error) {
	switch x := v.(type) {
	case []any:
		n, ok := i.(int64)
		if !ok {
			return nil, newErr("TypeError", "a list index must be an int, got a %s", typeName(i))
		}
		if n < 0 || n >= int64(len(x)) {
			return nil, newErr("IndexError", "list index out of range: %d", n)
		}
		return x[n], nil
	case map[string]any:
		k, ok := i.(string)
		if !ok {
			return nil, newErr("TypeError", "a map key must be a string, got a %s", typeName(i))
		}
		r, ok := x[k]
		if !ok {
			return nil, newErr("KeyError", "key not found: %s", k)
		}
		return r, nil
	}
	return nil, newErr("TypeError", "can't index a %s", typeName(v))
}

func evalCall(c evalCtx, x *callNode) (any, error) {
	if x.name == "default" {
		if len(x.args) != 2 {
			return nil, newErr("TypeError", "default takes 2 arguments, got %d", len(x.args))
		}
		v, err := evalNode(c, x.args[0])
		if err != nil {
			if we, ok := err.(*wfError); !ok || !(we.hasTag("KeyError") || we.hasTag("IndexError")) {
				return nil, err
			}
			v = nil
		}
		if v == nil {
			return evalNode(c, x.args[1])
		}
		return v, nil
	}
	args := make([]any, len(x.args))
	for i, a := range x.args {
		v, err := evalNode(c, a)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	return c.callFunc(x.name, args)
}

func evalBinary(c evalCtx, x *binaryNode) (any, error) {
	l, err := evalNode(c, x.l)
	if err != nil {
		return nil, err
	}
	if x.op == "and" || x.op == "or" {
		lb, ok := l.(bool)
		if !ok {
			return nil, newErr("TypeError", "%s needs bools, got a %s", x.op, typeName(l))
		}
		if (x.op == "and" && !lb) || (x.op == "or" && lb) {
			return lb, nil
		}
		r, err := evalNode(c, x.r)
		if err != nil {
			return nil, err
		}
		rb, ok := r.(bool)
		if !ok {
			return nil, newErr("TypeError", "%s needs bools, got a %s", x.op, typeName(r))
		}
		return rb, nil
	}
	r, err := evalNode(c, x.r)
	if err != nil {
		return nil, err
	}
	switch x.op {
	case "==":
		return equals(l, r), nil
	case "!=":
		return !equals(l, r), nil
	case "<", ">", "<=", ">=":
		return compare(x.op, l, r)
	case "in", "not in":
		var found bool
		switch coll := r.(type) {
		case []any:
			for _, e := range coll {
				if equals(e, l) {
					found = true
					break
				}
			}
		case map[string]any:
			k, ok := l.(string)
			if !ok {
				return nil, newErr("TypeError", "a map key must be a string, got a %s", typeName(l))
			}
			_, found = coll[k]
		default:
			return nil, newErr("TypeError", "in needs a list or a map on its right, got a %s", typeName(r))
		}
		return found == (x.op == "in"), nil
	}
	return arith(x.op, l, r)
}

func compare(op string, l, r any) (any, error) {
	var c int
	switch {
	case isNumber(l) && isNumber(r):
		li, lok := l.(int64)
		ri, rok := r.(int64)
		switch {
		case lok && rok:
			c = cmpOrdered(li, ri)
		default:
			c = cmpOrdered(toFloat(l), toFloat(r))
		}
	default:
		ls, lok := l.(string)
		rs, rok := r.(string)
		if !lok || !rok {
			return nil, newErr("TypeError", "unsupported operand types for %s: %s and %s", op, typeName(l), typeName(r))
		}
		c = strings.Compare(ls, rs)
	}
	switch op {
	case "<":
		return c < 0, nil
	case ">":
		return c > 0, nil
	case "<=":
		return c <= 0, nil
	}
	return c >= 0, nil
}

func cmpOrdered[T int64 | float64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func arith(op string, l, r any) (any, error) {
	if op == "+" {
		if ls, ok := l.(string); ok {
			if rs, ok := r.(string); ok {
				return ls + rs, nil
			}
		}
	}
	if !isNumber(l) || !isNumber(r) {
		return nil, newErr("TypeError", "unsupported operand types for %s: %s and %s", op, typeName(l), typeName(r))
	}
	li, lint := l.(int64)
	ri, rint := r.(int64)
	both := lint && rint
	switch op {
	case "+":
		if both {
			return li + ri, nil
		}
		return toFloat(l) + toFloat(r), nil
	case "-":
		if both {
			return li - ri, nil
		}
		return toFloat(l) - toFloat(r), nil
	case "*":
		if both {
			return li * ri, nil
		}
		return toFloat(l) * toFloat(r), nil
	case "/":
		if toFloat(r) == 0 {
			return nil, newErr("ZeroDivisionError", "division by zero")
		}
		return toFloat(l) / toFloat(r), nil
	case "//":
		if toFloat(r) == 0 {
			return nil, newErr("ZeroDivisionError", "division by zero")
		}
		if both {
			return li / ri, nil
		}
		return math.Trunc(toFloat(l) / toFloat(r)), nil
	case "%":
		if toFloat(r) == 0 {
			return nil, newErr("ZeroDivisionError", "modulo by zero")
		}
		if both {
			return li % ri, nil
		}
		return math.Mod(toFloat(l), toFloat(r)), nil
	}
	return nil, newErr("TypeError", "unknown operator %s", op)
}

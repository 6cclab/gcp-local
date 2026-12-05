// Package vtl runs the subset of Apache Velocity that API Gateway mapping
// templates use: references with properties, methods and indexes, #set,
// #if/#elseif/#else, #foreach with $foreach.hasNext, expressions, and the
// $input, $util, $context and $stageVariables objects. It is pure: a template
// and its variables in, text out. A directive or method outside the subset is
// an error that names it, so a template never half-works silently.
package vtl

import (
	"fmt"
	"strings"
)

// Object is a host object a template calls ($input, $util).
type Object interface {
	// Get reads a property ($input.body).
	Get(name string) (any, bool)
	// Call runs a method ($input.json('$')). An unknown method is an error.
	Call(name string, args []any) (any, error)
}

// Template is a parsed template.
type Template struct{ nodes []node }

// UnsupportedError reports a directive or method outside the subset.
type UnsupportedError struct{ What string }

func (e *UnsupportedError) Error() string {
	return e.What + " isn't supported by aws-local's mapping templates"
}

// Render parses and runs src.
func Render(src string, vars map[string]any) (string, error) {
	t, err := Parse(src)
	if err != nil {
		return "", err
	}
	return t.Execute(vars)
}

// ---- syntax tree ----

type node any

type textNode string
type refNode struct {
	ref   *ref
	quiet bool
	raw   string
}
type setNode struct {
	name string
	expr expr
}
type ifNode struct {
	conds  []expr
	blocks [][]node
	other  []node
}
type foreachNode struct {
	name string
	list expr
	body []node
}

type expr any

type ref struct {
	name  string
	steps []step
}
type step struct {
	prop  string
	call  bool
	args  []expr
	index expr
	isIdx bool
}
type lit struct{ v any }
type interp struct{ parts []node }
type listExpr struct{ items []expr }
type rangeExpr struct{ from, to expr }
type mapExpr struct{ keys, vals []expr }
type binExpr struct {
	op   string
	l, r expr
}
type notExpr struct{ e expr }
type negExpr struct{ e expr }

// ---- parser ----

type parser struct {
	s   []rune
	pos int
}

// Parse reads a template.
func Parse(src string) (*Template, error) {
	p := &parser{s: []rune(src)}
	nodes, end, err := p.block()
	if err != nil {
		return nil, err
	}
	if end != "" {
		return nil, fmt.Errorf("the template has a stray #%s", end)
	}
	return &Template{nodes}, nil
}

func (p *parser) more() bool { return p.pos < len(p.s) }
func (p *parser) peek(off int) rune {
	if p.pos+off < len(p.s) && p.pos+off >= 0 {
		return p.s[p.pos+off]
	}
	return 0
}
func isIdentStart(r rune) bool {
	return r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
}
func isDigit(r rune) bool     { return r >= '0' && r <= '9' }
func isIdentChar(r rune) bool { return isIdentStart(r) || isDigit(r) }
func (p *parser) skipSpace() {
	for p.more() && strings.ContainsRune(" \t\r\n", p.s[p.pos]) {
		p.pos++
	}
}
func (p *parser) gobbleNewline() {
	if p.peek(0) == '\n' {
		p.pos++
	} else if p.peek(0) == '\r' && p.peek(1) == '\n' {
		p.pos += 2
	}
}
func (p *parser) expect(r rune) error {
	p.skipSpace()
	if p.peek(0) != r {
		return fmt.Errorf("the template expected %q at position %d", r, p.pos)
	}
	p.pos++
	return nil
}

var unsupportedDirectives = map[string]bool{"macro": true, "parse": true, "include": true, "evaluate": true, "break": true, "stop": true, "define": true}
var parenDirectives = map[string]bool{"set": true, "if": true, "elseif": true, "foreach": true}

// directive recognises "#name" or "#{name}" at the cursor and returns the
// name and where it ends; "" means the # is plain text.
func (p *parser) directive() (string, int) {
	i := p.pos + 1
	braced := i < len(p.s) && p.s[i] == '{'
	if braced {
		i++
	}
	start := i
	for i < len(p.s) && (p.s[i] >= 'a' && p.s[i] <= 'z' || p.s[i] >= 'A' && p.s[i] <= 'Z') {
		i++
	}
	name := string(p.s[start:i])
	if braced {
		if i >= len(p.s) || p.s[i] != '}' {
			return "", 0
		}
		i++
	}
	if name == "end" || name == "else" || parenDirectives[name] || unsupportedDirectives[name] {
		if parenDirectives[name] {
			j := i
			for j < len(p.s) && (p.s[j] == ' ' || p.s[j] == '\t') {
				j++
			}
			if j >= len(p.s) || p.s[j] != '(' {
				return "", 0
			}
		}
		return name, i
	}
	return "", 0
}

// block reads nodes until #end, #else or #elseif, which it leaves unread and
// names, or until the end of the template.
func (p *parser) block() ([]node, string, error) {
	var nodes []node
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			nodes = append(nodes, textNode(text.String()))
			text.Reset()
		}
	}
	for p.more() {
		c := p.s[p.pos]
		switch {
		case c == '#' && p.peek(1) == '#':
			for p.more() && p.s[p.pos] != '\n' {
				p.pos++
			}
			p.gobbleNewline()
		case c == '#' && p.peek(1) == '*':
			end := strings.Index(string(p.s[p.pos:]), "*#")
			if end < 0 {
				return nil, "", fmt.Errorf("the template has a #* comment that never ends")
			}
			p.pos += len([]rune(string(p.s[p.pos:])[:end])) + 2
		case c == '#':
			name, end := p.directive()
			switch name {
			case "":
				text.WriteRune(c)
				p.pos++
			case "end", "else", "elseif":
				flush()
				return nodes, name, nil
			case "set", "if", "foreach":
				flush()
				p.pos = end
				var n node
				var err error
				switch name {
				case "set":
					n, err = p.parseSet()
				case "if":
					n, err = p.parseIf()
				default:
					n, err = p.parseForeach()
				}
				if err != nil {
					return nil, "", err
				}
				nodes = append(nodes, n)
			default:
				return nil, "", &UnsupportedError{"The directive #" + name}
			}
		case c == '$':
			start := p.pos
			r, quiet, ok, err := p.parseRef()
			if err != nil {
				return nil, "", err
			}
			if !ok {
				text.WriteRune(c)
				p.pos = start + 1
				continue
			}
			flush()
			nodes = append(nodes, refNode{r, quiet, string(p.s[start:p.pos])})
		default:
			text.WriteRune(c)
			p.pos++
		}
	}
	flush()
	return nodes, "", nil
}

func (p *parser) parseSet() (node, error) {
	if err := p.expect('('); err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.peek(0) != '$' {
		return nil, fmt.Errorf("#set needs a $variable on its left")
	}
	r, _, ok, err := p.parseRef()
	if err != nil || !ok {
		return nil, fmt.Errorf("#set needs a $variable on its left")
	}
	if len(r.steps) != 0 {
		return nil, &UnsupportedError{"Setting a property in #set"}
	}
	if err := p.expect('='); err != nil {
		return nil, err
	}
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if err := p.expect(')'); err != nil {
		return nil, err
	}
	p.gobbleNewline()
	return setNode{r.name, e}, nil
}

// consume skips over the directive the block stopped at.
func (p *parser) consume(name string) {
	_, end := p.directive()
	p.pos = end
	_ = name
}

func (p *parser) parseIf() (node, error) {
	n := ifNode{}
	for {
		if err := p.expect('('); err != nil {
			return nil, err
		}
		cond, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if err := p.expect(')'); err != nil {
			return nil, err
		}
		p.gobbleNewline()
		body, end, err := p.block()
		if err != nil {
			return nil, err
		}
		n.conds = append(n.conds, cond)
		n.blocks = append(n.blocks, body)
		switch end {
		case "elseif":
			p.consume(end)
			continue
		case "else":
			p.consume(end)
			p.gobbleNewline()
			other, end2, err := p.block()
			if err != nil {
				return nil, err
			}
			if end2 != "end" {
				return nil, fmt.Errorf("an #if with #else needs an #end")
			}
			n.other = other
			p.consume(end2)
		case "end":
			p.consume(end)
		default:
			return nil, fmt.Errorf("an #if needs an #end")
		}
		p.gobbleNewline()
		return n, nil
	}
}

func (p *parser) parseForeach() (node, error) {
	if err := p.expect('('); err != nil {
		return nil, err
	}
	p.skipSpace()
	r, _, ok, err := p.parseRef()
	if err != nil || !ok || len(r.steps) != 0 {
		return nil, fmt.Errorf("#foreach needs a $variable before in")
	}
	p.skipSpace()
	if !(p.peek(0) == 'i' && p.peek(1) == 'n' && !isIdentChar(p.peek(2))) {
		return nil, fmt.Errorf("#foreach needs the word in after its variable")
	}
	p.pos += 2
	list, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if err := p.expect(')'); err != nil {
		return nil, err
	}
	p.gobbleNewline()
	body, end, err := p.block()
	if err != nil {
		return nil, err
	}
	if end != "end" {
		return nil, fmt.Errorf("a #foreach needs an #end")
	}
	p.consume(end)
	p.gobbleNewline()
	return foreachNode{r.name, list, body}, nil
}

// parseRef reads a $reference at the cursor. ok is false when the $ starts
// no reference (it is then plain text).
func (p *parser) parseRef() (r *ref, quiet, ok bool, err error) {
	i := 1
	if p.peek(i) == '!' {
		quiet = true
		i++
	}
	braced := p.peek(i) == '{'
	if braced {
		i++
	}
	if !isIdentStart(p.peek(i)) {
		return nil, false, false, nil
	}
	p.pos += i
	r = &ref{name: p.ident()}
	for {
		switch {
		case p.peek(0) == '.' && isIdentStart(p.peek(1)):
			p.pos++
			st := step{prop: p.ident()}
			if p.peek(0) == '(' {
				st.call = true
				p.pos++
				if st.args, err = p.parseArgs(); err != nil {
					return nil, false, false, err
				}
			}
			r.steps = append(r.steps, st)
			continue
		case p.peek(0) == '[':
			p.pos++
			idx, err := p.parseExpr()
			if err != nil {
				return nil, false, false, err
			}
			if err := p.expect(']'); err != nil {
				return nil, false, false, err
			}
			r.steps = append(r.steps, step{index: idx, isIdx: true})
			continue
		}
		break
	}
	if braced {
		if err := p.expect('}'); err != nil {
			return nil, false, false, err
		}
	}
	return r, quiet, true, nil
}

func (p *parser) ident() string {
	start := p.pos
	for p.more() && (isIdentChar(p.s[p.pos]) || p.s[p.pos] == '-' && isIdentChar(p.peek(1))) {
		p.pos++
	}
	return string(p.s[start:p.pos])
}

func (p *parser) parseArgs() ([]expr, error) {
	var args []expr
	p.skipSpace()
	if p.peek(0) == ')' {
		p.pos++
		return args, nil
	}
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		args = append(args, e)
		p.skipSpace()
		switch p.peek(0) {
		case ',':
			p.pos++
		case ')':
			p.pos++
			return args, nil
		default:
			return nil, fmt.Errorf("the template has a method call that never closes, at position %d", p.pos)
		}
	}
}

// Expressions, lowest precedence first.
var levels = [][]string{{"||"}, {"&&"}, {"==", "!="}, {"<=", ">=", "<", ">"}, {"+", "-"}, {"*", "/", "%"}}

func (p *parser) parseExpr() (expr, error) { return p.parseLevel(0) }

func (p *parser) parseLevel(level int) (expr, error) {
	if level == len(levels) {
		return p.parseUnary()
	}
	left, err := p.parseLevel(level + 1)
	if err != nil {
		return nil, err
	}
	for {
		p.skipSpace()
		matched := ""
		for _, op := range levels[level] {
			if strings.HasPrefix(string(p.s[p.pos:min(len(p.s), p.pos+len(op))]), op) {
				// "<" must not eat the start of "<=", and "=" alone isn't an operator.
				matched = op
				break
			}
		}
		if matched == "" {
			return left, nil
		}
		p.pos += len(matched)
		right, err := p.parseLevel(level + 1)
		if err != nil {
			return nil, err
		}
		left = binExpr{matched, left, right}
	}
}

func (p *parser) parseUnary() (expr, error) {
	p.skipSpace()
	switch {
	case p.peek(0) == '!' && p.peek(1) != '=':
		p.pos++
		e, err := p.parseUnary()
		return notExpr{e}, err
	case p.peek(0) == '-' && !isDigit(p.peek(1)):
		p.pos++
		e, err := p.parseUnary()
		return negExpr{e}, err
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (expr, error) {
	p.skipSpace()
	c := p.peek(0)
	switch {
	case c == '$':
		r, _, ok, err := p.parseRef()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("the template has a $ that starts no reference, at position %d", p.pos)
		}
		return r, nil
	case c == '(':
		p.pos++
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		return e, p.expect(')')
	case c == '\'':
		s, err := p.quoted('\'')
		return lit{s}, err
	case c == '"':
		s, err := p.quoted('"')
		if err != nil {
			return nil, err
		}
		if !strings.ContainsAny(s, "$") {
			return lit{s}, nil
		}
		sub := &parser{s: []rune(s)}
		nodes, end, err := sub.block()
		if err != nil || end != "" {
			return nil, fmt.Errorf("the template has a string with a bad reference: %q", s)
		}
		return interp{nodes}, nil
	case c == '[':
		p.pos++
		p.skipSpace()
		if p.peek(0) == ']' {
			p.pos++
			return listExpr{}, nil
		}
		first, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.peek(0) == '.' && p.peek(1) == '.' {
			p.pos += 2
			to, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			return rangeExpr{first, to}, p.expect(']')
		}
		items := []expr{first}
		for {
			p.skipSpace()
			if p.peek(0) == ']' {
				p.pos++
				return listExpr{items}, nil
			}
			if err := p.expect(','); err != nil {
				return nil, err
			}
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			items = append(items, e)
		}
	case c == '{':
		p.pos++
		m := mapExpr{}
		for {
			p.skipSpace()
			if p.peek(0) == '}' {
				p.pos++
				return m, nil
			}
			if len(m.keys) > 0 {
				if err := p.expect(','); err != nil {
					return nil, err
				}
			}
			k, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expect(':'); err != nil {
				return nil, err
			}
			v, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			m.keys, m.vals = append(m.keys, k), append(m.vals, v)
		}
	case isDigit(c) || c == '-':
		start := p.pos
		p.pos++
		for isDigit(p.peek(0)) || p.peek(0) == '.' && isDigit(p.peek(1)) {
			p.pos++
		}
		var f float64
		if _, err := fmt.Sscanf(string(p.s[start:p.pos]), "%g", &f); err != nil {
			return nil, fmt.Errorf("the template has a bad number %q", string(p.s[start:p.pos]))
		}
		return lit{f}, nil
	case isIdentStart(c):
		w := p.ident()
		switch w {
		case "true":
			return lit{true}, nil
		case "false":
			return lit{false}, nil
		case "null":
			return lit{nil}, nil
		}
		return nil, fmt.Errorf("the template has an unexpected word %q at position %d", w, p.pos)
	}
	return nil, fmt.Errorf("the template has an unexpected %q at position %d", string(c), p.pos)
}

// quoted reads a string whose quote is doubled to put one inside.
func (p *parser) quoted(q rune) (string, error) {
	p.pos++
	var b strings.Builder
	for p.more() {
		c := p.s[p.pos]
		if c == q {
			if p.peek(1) == q {
				b.WriteRune(q)
				p.pos += 2
				continue
			}
			p.pos++
			return b.String(), nil
		}
		b.WriteRune(c)
		p.pos++
	}
	return "", fmt.Errorf("the template has a string that never closes")
}

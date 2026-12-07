package expr

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type token struct {
	kind byte // n number, s string, i identifier, p punctuation
	text string
	num  float64
}

type parser struct {
	src  string
	toks []token
	pos  int
}

// node is a parsed expression, evaluated on demand so && and || can skip
// their right side.
type node func(*Env) (any, error)

func (p *parser) lex() error {
	s := p.src
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(s) {
					return fmt.Errorf("unclosed string in %s", s)
				}
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			p.toks = append(p.toks, token{kind: 's', text: b.String()})
			i = j + 1
		case c >= '0' && c <= '9' || c == '-' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' && p.wantsOperand():
			j := i + 1
			for j < len(s) && (isIdent(s[j]) || s[j] == '.' || (s[j] == '-' || s[j] == '+') && (s[j-1] == 'e' || s[j-1] == 'E')) {
				j++
			}
			f, ok := parseNumber(s[i:j])
			if !ok {
				return fmt.Errorf("%q isn't a number", s[i:j])
			}
			p.toks = append(p.toks, token{kind: 'n', text: s[i:j], num: f})
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(s) && isIdent(s[j]) {
				j++
			}
			p.toks = append(p.toks, token{kind: 'i', text: s[i:j]})
			i = j
		default:
			two := ""
			if i+1 < len(s) {
				two = s[i : i+2]
			}
			switch two {
			case "==", "!=", "<=", ">=", "&&", "||":
				p.toks = append(p.toks, token{kind: 'p', text: two})
				i += 2
				continue
			}
			if !strings.ContainsRune("()[].,!<>*", rune(c)) {
				return fmt.Errorf("unexpected %q in %s", c, s)
			}
			p.toks = append(p.toks, token{kind: 'p', text: string(c)})
			i++
		}
	}
	return nil
}

// wantsOperand reports whether a - here starts a negative number rather
// than following a value.
func (p *parser) wantsOperand() bool {
	if len(p.toks) == 0 {
		return true
	}
	last := p.toks[len(p.toks)-1]
	return last.kind == 'p' && last.text != ")" && last.text != "]"
}

func isIdentStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isIdent(c byte) bool      { return isIdentStart(c) || c >= '0' && c <= '9' || c == '-' }

func (p *parser) peek(text string) bool {
	return p.pos < len(p.toks) && p.toks[p.pos].kind == 'p' && p.toks[p.pos].text == text
}

func (p *parser) expect(text string) error {
	if !p.peek(text) {
		return fmt.Errorf("expected %q in %s", text, p.src)
	}
	p.pos++
	return nil
}

func (p *parser) or() (node, error)  { return p.logical("||", p.and, true) }
func (p *parser) and() (node, error) { return p.logical("&&", p.equality, false) }

// logical parses a chain of && or ||, which returns the first operand that
// decides it, as GitHub's do.
func (p *parser) logical(op string, next func() (node, error), or bool) (node, error) {
	left, err := next()
	if err != nil {
		return nil, err
	}
	for p.peek(op) {
		p.pos++
		right, err := next()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(e *Env) (any, error) {
			v, err := l(e)
			if err != nil || Truthy(v) == or {
				return v, err
			}
			return right(e)
		}
	}
	return left, nil
}

func (p *parser) equality() (node, error) {
	left, err := p.comparison()
	if err != nil {
		return nil, err
	}
	for p.peek("==") || p.peek("!=") {
		negate := p.toks[p.pos].text == "!="
		p.pos++
		right, err := p.comparison()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(e *Env) (any, error) {
			a, b, err := both(e, l, right)
			return Equal(a, b) != negate, err
		}
	}
	return left, nil
}

func (p *parser) comparison() (node, error) {
	left, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.peek("<") || p.peek("<=") || p.peek(">") || p.peek(">=") {
		op := p.toks[p.pos].text
		p.pos++
		right, err := p.unary()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(e *Env) (any, error) {
			a, b, err := both(e, l, right)
			if err != nil {
				return nil, err
			}
			c, ok := compare(a, b)
			if !ok {
				return false, nil
			}
			switch op {
			case "<":
				return c < 0, nil
			case "<=":
				return c <= 0, nil
			case ">":
				return c > 0, nil
			}
			return c >= 0, nil
		}
	}
	return left, nil
}

func both(e *Env, a, b node) (any, any, error) {
	x, err := a(e)
	if err != nil {
		return nil, nil, err
	}
	y, err := b(e)
	return x, y, err
}

func (p *parser) unary() (node, error) {
	if p.peek("!") {
		p.pos++
		inner, err := p.unary()
		if err != nil {
			return nil, err
		}
		return func(e *Env) (any, error) {
			v, err := inner(e)
			return !Truthy(v), err
		}, nil
	}
	return p.postfix()
}

func (p *parser) postfix() (node, error) {
	n, err := p.primary()
	if err != nil {
		return nil, err
	}
	for {
		switch {
		case p.peek("."):
			p.pos++
			if p.peek("*") {
				p.pos++
				n = star(n)
				continue
			}
			if p.pos >= len(p.toks) || p.toks[p.pos].kind != 'i' {
				return nil, fmt.Errorf("expected a property name after . in %s", p.src)
			}
			name := p.toks[p.pos].text
			p.pos++
			n = index(n, func(*Env) (any, error) { return name, nil })
		case p.peek("["):
			p.pos++
			if p.peek("*") {
				p.pos++
				if err := p.expect("]"); err != nil {
					return nil, err
				}
				n = star(n)
				continue
			}
			key, err := p.or()
			if err != nil {
				return nil, err
			}
			if err := p.expect("]"); err != nil {
				return nil, err
			}
			n = index(n, key)
		default:
			return n, nil
		}
	}
}

// index looks a key up in an object or an index in an array; anything
// missing is null.
func index(of, key node) node {
	return func(e *Env) (any, error) {
		v, k, err := both(e, of, key)
		if err != nil {
			return nil, err
		}
		if f, ok := v.(filtered); ok {
			var out filtered
			for _, item := range f {
				if got := lookup(item, k); got != nil {
					out = append(out, got)
				}
			}
			return out, nil
		}
		return lookup(v, k), nil
	}
}

func lookup(v, k any) any {
	switch v := normalize(v).(type) {
	case *Object:
		if s, ok := k.(string); ok {
			got, _ := v.Get(s)
			return got
		}
		got, _ := v.Get(String(k))
		return got
	case []any:
		n := number(k)
		if n >= 0 && int(n) < len(v) && float64(int(n)) == n {
			return v[int(n)]
		}
	}
	return nil
}

// star is the * filter: an object's values or an array's items, which
// property access then maps over.
func star(of node) node {
	return func(e *Env) (any, error) {
		v, err := of(e)
		if err != nil {
			return nil, err
		}
		switch v := normalize(v).(type) {
		case *Object:
			out := filtered{}
			for _, k := range v.Keys() {
				item, _ := v.Get(k)
				out = append(out, item)
			}
			return out, nil
		case []any:
			return filtered(v), nil
		}
		return filtered{}, nil
	}
}

func (p *parser) primary() (node, error) {
	if p.pos >= len(p.toks) {
		return nil, fmt.Errorf("%s ends too early", p.src)
	}
	t := p.toks[p.pos]
	p.pos++
	switch t.kind {
	case 'n':
		return constant(t.num), nil
	case 's':
		return constant(t.text), nil
	case 'i':
		switch strings.ToLower(t.text) {
		case "true":
			return constant(true), nil
		case "false":
			return constant(false), nil
		case "null":
			return constant(nil), nil
		}
		if p.peek("(") {
			p.pos++
			var args []node
			for !p.peek(")") {
				arg, err := p.or()
				if err != nil {
					return nil, err
				}
				args = append(args, arg)
				if !p.peek(")") {
					if err := p.expect(","); err != nil {
						return nil, err
					}
				}
			}
			p.pos++
			return call(t.text, args)
		}
		name := t.text
		return func(e *Env) (any, error) {
			for k, v := range e.Contexts {
				if strings.EqualFold(k, name) {
					return normalize(v), nil
				}
			}
			return nil, fmt.Errorf("Unrecognized named-value: '%s'", name)
		}, nil
	case 'p':
		if t.text == "(" {
			n, err := p.or()
			if err != nil {
				return nil, err
			}
			return n, p.expect(")")
		}
	}
	return nil, fmt.Errorf("unexpected %q in %s", t.text, p.src)
}

func constant(v any) node { return func(*Env) (any, error) { return v, nil } }

func call(name string, args []node) (node, error) {
	fn := strings.ToLower(name)
	arity := map[string][2]int{
		"contains": {2, 2}, "startswith": {2, 2}, "endswith": {2, 2}, "format": {1, 1 << 20},
		"join": {1, 2}, "tojson": {1, 1}, "fromjson": {1, 1},
		"success": {0, 0}, "failure": {0, 0}, "always": {0, 0}, "cancelled": {0, 0},
	}
	if fn == "hashfiles" {
		return nil, errors.New("github-local can't evaluate hashFiles() here")
	}
	n, known := arity[fn]
	if !known {
		return nil, fmt.Errorf("Unrecognized function: '%s'", name)
	}
	if len(args) < n[0] || len(args) > n[1] {
		return nil, fmt.Errorf("%s() takes %d to %d arguments, not %d", name, n[0], n[1], len(args))
	}
	return func(e *Env) (any, error) {
		vals := make([]any, len(args))
		for i, a := range args {
			v, err := a(e)
			if err != nil {
				return nil, err
			}
			vals[i] = normalize(v)
		}
		switch fn {
		case "success", "failure", "always", "cancelled":
			if e.Status == nil {
				return nil, fmt.Errorf("%s() isn't allowed here", name)
			}
			return e.Status(fn), nil
		case "contains":
			if arr, ok := vals[0].([]any); ok {
				for _, item := range arr {
					if Equal(item, vals[1]) {
						return true, nil
					}
				}
				return false, nil
			}
			return strings.Contains(strings.ToLower(String(vals[0])), strings.ToLower(String(vals[1]))), nil
		case "startswith":
			return strings.HasPrefix(strings.ToLower(String(vals[0])), strings.ToLower(String(vals[1]))), nil
		case "endswith":
			return strings.HasSuffix(strings.ToLower(String(vals[0])), strings.ToLower(String(vals[1]))), nil
		case "format":
			return format(String(vals[0]), vals[1:])
		case "join":
			sep := ","
			if len(vals) == 2 {
				sep = String(vals[1])
			}
			arr, ok := vals[0].([]any)
			if !ok {
				return String(vals[0]), nil
			}
			parts := make([]string, len(arr))
			for i, item := range arr {
				parts[i] = String(item)
			}
			return strings.Join(parts, sep), nil
		case "tojson":
			data, err := json.MarshalIndent(vals[0], "", "  ")
			return string(data), err
		case "fromjson":
			v, err := ParseJSON(String(vals[0]))
			if err != nil {
				return nil, fmt.Errorf("fromJSON: %w", err)
			}
			return v, nil
		}
		return nil, nil
	}, nil
}

// format replaces {0}, {1} … with its arguments; {{ and }} are braces.
func format(f string, args []any) (string, error) {
	var b strings.Builder
	for i := 0; i < len(f); i++ {
		switch {
		case strings.HasPrefix(f[i:], "{{"), strings.HasPrefix(f[i:], "}}"):
			b.WriteByte(f[i])
			i++
		case f[i] == '{':
			end := strings.IndexByte(f[i:], '}')
			if end < 0 {
				return "", fmt.Errorf("format: unclosed { in %q", f)
			}
			var n int
			if _, err := fmt.Sscanf(f[i+1:i+end], "%d", &n); err != nil || n < 0 || n >= len(args) {
				return "", fmt.Errorf("format: no argument for %s in %q", f[i:i+end+1], f)
			}
			b.WriteString(String(args[n]))
			i += end
		default:
			b.WriteByte(f[i])
		}
	}
	return b.String(), nil
}

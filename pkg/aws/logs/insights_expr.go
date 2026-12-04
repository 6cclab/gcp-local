package logs

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var fieldName = regexp.MustCompile("^(?:[@_a-zA-Z][@_a-zA-Z0-9.]*|`[^`]+`)$")

func parseFieldList(s string) ([]string, error) {
	fields := splitTop(s, ",")
	for i, name := range fields {
		if !fieldName.MatchString(name) {
			return nil, fmt.Errorf("expected a field name, found %q", name)
		}
		fields[i] = strings.Trim(name, "`")
	}
	return fields, nil
}

func parseProjection(s string) ([]string, error) {
	fields := splitTop(s, ",")
	for i, field := range fields {
		if !validProjection(field) {
			return nil, fmt.Errorf("expected a field name, found %q", field)
		}
		fields[i] = strings.Trim(field, "`")
	}
	return fields, nil
}

func validProjection(s string) bool {
	return fieldName.MatchString(s) || callPattern.MatchString(s)
}

// splitTop keeps separators inside calls and literals with their arguments.
func splitTop(s, sep string) []string {
	var parts []string
	var quote byte
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && len(s)-i >= len(sep) && strings.EqualFold(s[i:i+len(sep)], sep):
			if sep != "," && (i == 0 || i+len(sep) == len(s) ||
				!unicode.IsSpace(rune(s[i-1])) || !unicode.IsSpace(rune(s[i+len(sep)]))) {
				continue
			}
			parts = append(parts, strings.TrimSpace(s[start:i]))
			i += len(sep) - 1
			start = i + 1
		}
	}
	return append(parts, strings.TrimSpace(s[start:]))
}

func namedExpression(s string) (source, name string, err error) {
	parts := splitTop(s, "as")
	if len(parts) == 1 && parts[0] != "" {
		return parts[0], parts[0], nil
	}
	if len(parts) != 2 || parts[0] == "" || !fieldName.MatchString(parts[1]) {
		return "", "", fmt.Errorf("invalid expression or alias %q", s)
	}
	return parts[0], strings.Trim(parts[1], "`"), nil
}

type queryColumn struct {
	name string
	expr *expression
}

func parseColumns(s string) ([]queryColumn, error) {
	var columns []queryColumn
	for _, part := range splitTop(s, ",") {
		source, name, err := namedExpression(part)
		if err != nil {
			return nil, err
		}
		expr, err := parseExpression(source)
		if err != nil {
			return nil, err
		}
		if source == name && expr.field != "" {
			name = expr.field
		}
		columns = append(columns, queryColumn{name, expr})
	}
	return columns, nil
}

type expression struct {
	field   string
	literal string
	op      string
	args    []*expression
}

var expressionToken = regexp.MustCompile("^(?:[0-9]+(?:\\.[0-9]*)?(?:[eE][+-]?[0-9]+)?|\\.[0-9]+(?:[eE][+-]?[0-9]+)?|[@_a-zA-Z][@_a-zA-Z0-9.]*|`[^`]+`|\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|[(),+*/-])")

type expressionParser struct {
	rest  string
	token string
}

func (p *expressionParser) advance() {
	p.rest = strings.TrimLeftFunc(p.rest, unicode.IsSpace)
	p.token = expressionToken.FindString(p.rest)
	if p.token == "" && p.rest != "" {
		p.token = p.rest[:1]
	}
	p.rest = p.rest[len(p.token):]
}

func parseExpression(s string) (*expression, error) {
	p := expressionParser{rest: s}
	p.advance()
	expr, err := p.binary(1)
	if err == nil && p.token != "" {
		return nil, fmt.Errorf("unexpected %q in expression %q", p.token, s)
	}
	return expr, err
}

func precedence(op string) int {
	switch op {
	case "+", "-":
		return 1
	case "*", "/":
		return 2
	}
	return 0
}

func (p *expressionParser) binary(minPrecedence int) (*expression, error) {
	left, err := p.primary()
	if err != nil {
		return nil, err
	}
	for precedence(p.token) >= minPrecedence {
		op := p.token
		p.advance()
		right, err := p.binary(precedence(op) + 1)
		if err != nil {
			return nil, err
		}
		left = &expression{op: op, args: []*expression{left, right}}
	}
	return left, nil
}

func (p *expressionParser) primary() (*expression, error) {
	token := p.token
	p.advance()
	switch {
	case token == "+" || token == "-":
		arg, err := p.primary()
		return &expression{op: token, args: []*expression{arg}}, err
	case token == "(":
		expr, err := p.binary(1)
		if err != nil {
			return nil, err
		}
		if p.token != ")" {
			return nil, fmt.Errorf("expected ) in expression")
		}
		p.advance()
		return expr, nil
	case len(token) >= 2 && (token[0] == '"' || token[0] == '\''):
		value, err := unquoteString(token)
		return &expression{literal: value}, err
	case fieldName.MatchString(token):
		if p.token == "(" {
			return p.call(token)
		}
		return &expression{field: strings.Trim(token, "`")}, nil
	default:
		if _, ok := number(token); ok {
			return &expression{literal: token}, nil
		}
		return nil, fmt.Errorf("expected an expression, found %q", token)
	}
}

func unquoteString(token string) (string, error) {
	quote := token[0]
	content := token[1 : len(token)-1]
	var value strings.Builder
	for len(content) > 0 {
		r, multibyte, rest, err := strconv.UnquoteChar(content, quote)
		if err != nil {
			return "", fmt.Errorf("invalid string literal %q", token)
		}
		if multibyte {
			value.WriteRune(r)
		} else {
			value.WriteByte(byte(r))
		}
		content = rest
	}
	return value.String(), nil
}

func (p *expressionParser) call(name string) (*expression, error) {
	op := strings.ToLower(name)
	minArgs, maxArgs := 1, 1
	switch op {
	case "concat", "coalesce":
		maxArgs = math.MaxInt
	case "trim":
		maxArgs = 2
	case "strlen", "tolower", "toupper", "ispresent", "frommillis", "tomillis":
	default:
		return nil, fmt.Errorf("unknown function %q", name)
	}
	p.advance()
	expr := &expression{op: op}
	if p.token != ")" {
		for {
			arg, err := p.binary(1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			expr.args = append(expr.args, arg)
			if p.token != "," {
				break
			}
			p.advance()
		}
	}
	if p.token != ")" {
		return nil, fmt.Errorf("expected ) after %s arguments", name)
	}
	p.advance()
	if len(expr.args) < minArgs || len(expr.args) > maxArgs {
		return nil, fmt.Errorf("invalid number of arguments to %s", name)
	}
	return expr, nil
}

func (e *expression) eval(row queryRow) (string, bool) {
	if e.field != "" {
		return row.get(e.field)
	}
	if e.op == "" {
		return e.literal, true
	}
	if e.op == "coalesce" {
		for _, arg := range e.args {
			if value, ok := arg.eval(row); ok {
				return value, true
			}
		}
		return "", false
	}
	value, present := e.args[0].eval(row)
	if e.op == "ispresent" {
		return strconv.FormatBool(present), true
	}
	if !present {
		return "", false
	}
	switch e.op {
	case "concat":
		var joined strings.Builder
		joined.WriteString(value)
		for _, arg := range e.args[1:] {
			part, ok := arg.eval(row)
			if !ok {
				return "", false
			}
			joined.WriteString(part)
		}
		return joined.String(), true
	case "strlen":
		return strconv.Itoa(utf8.RuneCountInString(value)), true
	case "tolower":
		return strings.ToLower(value), true
	case "toupper":
		return strings.ToUpper(value), true
	case "trim":
		if len(e.args) == 1 {
			return strings.TrimSpace(value), true
		}
		cutset, ok := e.args[1].eval(row)
		return strings.Trim(value, cutset), ok
	case "frommillis":
		n, ok := number(value)
		if !ok || n < math.MinInt64 || n >= -float64(math.MinInt64) {
			return "", false
		}
		return formatTimestamp(int64(n)), true
	case "tomillis":
		n, ok := numericValue(value)
		return formatNumber(n), ok
	}
	return e.arithmetic(row, value)
}

func (e *expression) arithmetic(row queryRow, value string) (string, bool) {
	a, ok := number(value)
	if !ok {
		return "", false
	}
	if len(e.args) == 1 {
		if e.op == "-" {
			a = -a
		}
		return formatNumber(a), true
	}
	right, ok := e.args[1].eval(row)
	if !ok {
		return "", false
	}
	b, ok := number(right)
	if !ok {
		return "", false
	}
	switch e.op {
	case "+":
		a += b
	case "-":
		a -= b
	case "*":
		a *= b
	case "/":
		a /= b
	}
	if math.IsInf(a, 0) || math.IsNaN(a) {
		return "", false
	}
	return formatNumber(a), true
}

func number(s string) (float64, bool) {
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func formatNumber(n float64) string {
	return strconv.FormatFloat(n, 'f', -1, 64)
}

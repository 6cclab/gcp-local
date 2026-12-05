package logs

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Pattern is a compiled CloudWatch Logs filter pattern. Three languages share
// one syntax slot, told apart by the first character:
//
//	ERROR "not found" -debug ?warn ?fatal   terms (unstructured text)
//	{ $.level = "error" && $.code > 400 }   JSON properties
//	[ip, user, ..., status = 4*, bytes]     space-delimited fields
//
// Matching is case sensitive, as in CloudWatch. A bare term matches whole
// words (a delimiter is anything that isn't a letter, digit or underscore); a
// quoted phrase matches as plain text.
type Pattern struct{ match func(msg string) bool }

// ParsePattern compiles a filter pattern. The empty pattern matches everything.
func ParsePattern(s string) (*Pattern, error) {
	s = strings.TrimSpace(s)
	var (
		f   func(string) bool
		err error
	)
	switch {
	case s == "":
		f = func(string) bool { return true }
	case s[0] == '{':
		f, err = parseJSONPattern(s)
	case s[0] == '[':
		f, err = parseDelimitedPattern(s)
	default:
		f, err = parseTermPattern(s)
	}
	if err != nil {
		return nil, err
	}
	return &Pattern{f}, nil
}

// Match reports whether a log message passes the pattern.
func (p *Pattern) Match(msg string) bool { return p.match(msg) }

// --- literals shared by the JSON and space-delimited languages ---

type literal struct {
	kind string // "str", "num", "re"
	s    string
	n    float64
	re   *regexp.Regexp // "re" patterns, or "str" values with a * wildcard
}

func newLiteral(t tok) (literal, error) {
	switch t.kind {
	case "num":
		n, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return literal{}, fmt.Errorf("%q isn't a number", t.text)
		}
		return literal{kind: "num", n: n, s: t.text}, nil
	case "re":
		re, err := regexp.Compile(t.text)
		if err != nil {
			return literal{}, fmt.Errorf("the regular expression %%%s%% isn't valid: %v", t.text, err)
		}
		return literal{kind: "re", s: t.text, re: re}, nil
	case "str", "word":
		l := literal{kind: "str", s: t.text}
		if strings.Contains(t.text, "*") {
			parts := strings.Split(t.text, "*")
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			l.re = regexp.MustCompile("(?s)^" + strings.Join(parts, ".*") + "$")
		}
		return l, nil
	}
	return literal{}, fmt.Errorf("expected a value, found %q", t.text)
}

func (l literal) equalsString(v string) bool {
	switch {
	case l.kind == "re":
		return l.re.MatchString(v)
	case l.re != nil:
		return l.re.MatchString(v)
	case l.kind == "num":
		return v == l.s
	}
	return v == l.s
}

func compareNum(a float64, op string, b float64) bool {
	switch op {
	case "=":
		return a == b
	case "!=":
		return a != b
	case ">":
		return a > b
	case "<":
		return a < b
	case ">=":
		return a >= b
	case "<=":
		return a <= b
	}
	return false
}

// --- lexer ---

type tok struct{ kind, text string }

// lex splits a pattern body. Kinds: sel ($.a.b[0]), str ("..."), re (%...%),
// op, word (anything else: keywords, names, numbers, bare values), and the
// punctuation ( ) [ ] , && || as themselves.
func lex(s string, selectors bool) ([]tok, error) {
	var out []tok
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '(' || c == ')' || c == '[' || c == ']' || c == ',':
			out = append(out, tok{string(c), string(c)})
			i++
		case strings.HasPrefix(s[i:], "&&") || strings.HasPrefix(s[i:], "||"):
			out = append(out, tok{s[i : i+2], s[i : i+2]})
			i += 2
		case strings.HasPrefix(s[i:], "!=") || strings.HasPrefix(s[i:], ">=") || strings.HasPrefix(s[i:], "<="):
			out = append(out, tok{"op", s[i : i+2]})
			i += 2
		case c == '=' || c == '>' || c == '<':
			out = append(out, tok{"op", string(c)})
			i++
		case c == '"':
			j := i + 1
			var sb strings.Builder
			for ; j < len(s) && s[j] != '"'; j++ {
				if s[j] == '\\' && j+1 < len(s) {
					j++
				}
				sb.WriteByte(s[j])
			}
			if j >= len(s) {
				return nil, fmt.Errorf("a quoted string isn't closed")
			}
			out = append(out, tok{"str", sb.String()})
			i = j + 1
		case c == '%':
			j := strings.IndexByte(s[i+1:], '%')
			if j < 0 {
				return nil, fmt.Errorf("a regular expression isn't closed with %%")
			}
			out = append(out, tok{"re", s[i+1 : i+1+j]})
			i += j + 2
		case c == '$' && selectors:
			j := i + 1
			for j < len(s) {
				if s[j] == '.' {
					j++
					for j < len(s) && !strings.ContainsRune(" \t\n\r()=!<>&|,[]", rune(s[j])) {
						j++
					}
				} else if s[j] == '[' {
					k := strings.IndexByte(s[j:], ']')
					if k < 0 {
						return nil, fmt.Errorf("the property selector %q has an unclosed [", s[i:])
					}
					j += k + 1
				} else {
					break
				}
			}
			out = append(out, tok{"sel", s[i:j]})
			i = j
		default:
			j := i
			for j < len(s) && !strings.ContainsRune(" \t\n\r()=!<>&|,[]\"%", rune(s[j])) {
				j++
			}
			if j == i {
				return nil, fmt.Errorf("unexpected %q", string(c))
			}
			text := s[i:j]
			kind := "word"
			if _, err := strconv.ParseFloat(text, 64); err == nil {
				kind = "num"
			}
			out = append(out, tok{kind, text})
			i = j
		}
	}
	return out, nil
}

func isKeyword(t tok, kw string) bool { return t.kind == "word" && strings.EqualFold(t.text, kw) }

// --- unstructured terms ---

type term struct {
	text  string
	re    *regexp.Regexp
	whole bool // bare term: match whole words only
}

func (t term) matches(msg string) bool {
	if t.re != nil {
		return t.re.MatchString(msg)
	}
	if !t.whole {
		return strings.Contains(msg, t.text)
	}
	for from := 0; ; {
		i := strings.Index(msg[from:], t.text)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(t.text)
		if (start == 0 || !wordChar(lastRune(msg[:start]))) && (end == len(msg) || !wordChar(firstRune(msg[end:]))) {
			return true
		}
		from = start + 1
	}
}

func wordChar(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return 0
}

func lastRune(s string) rune {
	var last rune
	for _, r := range s {
		last = r
	}
	return last
}

func parseTermPattern(s string) (func(string) bool, error) {
	var all, none, any []term
	i := 0
	for i < len(s) {
		if s[i] == ' ' || s[i] == '\t' {
			i++
			continue
		}
		prefix := byte(0)
		if s[i] == '-' || s[i] == '?' {
			prefix = s[i]
			i++
			if i >= len(s) || s[i] == ' ' {
				return nil, fmt.Errorf("%q needs a term after it", string(prefix))
			}
		}
		var t term
		switch s[i] {
		case '"':
			j := strings.IndexByte(s[i+1:], '"')
			if j < 0 {
				return nil, fmt.Errorf("a quoted phrase isn't closed")
			}
			t = term{text: s[i+1 : i+1+j]}
			i += j + 2
		case '%':
			j := strings.IndexByte(s[i+1:], '%')
			if j < 0 {
				return nil, fmt.Errorf("a regular expression isn't closed with %%")
			}
			re, err := regexp.Compile(s[i+1 : i+1+j])
			if err != nil {
				return nil, fmt.Errorf("the regular expression isn't valid: %v", err)
			}
			t = term{re: re}
			i += j + 2
		default:
			j := i
			for j < len(s) && s[j] != ' ' && s[j] != '\t' {
				j++
			}
			t = term{text: s[i:j], whole: true}
			i = j
		}
		switch prefix {
		case '-':
			none = append(none, t)
		case '?':
			any = append(any, t)
		default:
			all = append(all, t)
		}
	}
	return func(msg string) bool {
		for _, t := range all {
			if !t.matches(msg) {
				return false
			}
		}
		for _, t := range none {
			if t.matches(msg) {
				return false
			}
		}
		if len(any) == 0 {
			return true
		}
		for _, t := range any {
			if t.matches(msg) {
				return true
			}
		}
		return false
	}, nil
}

// --- JSON patterns ---

type pathStep struct {
	key  string
	idx  int
	star bool
	isIx bool
}

func parseSelector(s string) ([]pathStep, error) {
	var steps []pathStep
	rest := strings.TrimPrefix(s, "$")
	for rest != "" {
		switch rest[0] {
		case '.':
			end := 1
			for end < len(rest) && rest[end] != '.' && rest[end] != '[' {
				end++
			}
			if end == 1 {
				return nil, fmt.Errorf("the property selector %q has an empty name", s)
			}
			steps = append(steps, pathStep{key: rest[1:end]})
			rest = rest[end:]
		case '[':
			end := strings.IndexByte(rest, ']')
			if end < 2 {
				return nil, fmt.Errorf("the property selector %q has an invalid index", s)
			}
			inner := strings.Trim(rest[1:end], `"'`)
			switch {
			case inner == "*":
				steps = append(steps, pathStep{star: true})
			case rest[1] == '"' || rest[1] == '\'':
				steps = append(steps, pathStep{key: inner})
			default:
				n, err := strconv.Atoi(inner)
				if err != nil || n < 0 {
					return nil, fmt.Errorf("the property selector %q has the index [%s]; use a number or *", s, inner)
				}
				steps = append(steps, pathStep{idx: n, isIx: true})
			}
			rest = rest[end+1:]
		default:
			return nil, fmt.Errorf("the property selector %q isn't valid", s)
		}
	}
	return steps, nil
}

// resolve returns every value the selector reaches. A JSON null that is
// present comes back as a nil element, so "present" is len > 0.
func resolve(root any, steps []pathStep) []any {
	cur := []any{root}
	for _, st := range steps {
		var next []any
		for _, v := range cur {
			switch {
			case st.star:
				if a, ok := v.([]any); ok {
					next = append(next, a...)
				}
			case st.isIx:
				if a, ok := v.([]any); ok && st.idx < len(a) {
					next = append(next, a[st.idx])
				}
			default:
				if m, ok := v.(map[string]any); ok {
					if x, found := m[st.key]; found {
						next = append(next, x)
					}
				}
			}
		}
		cur = next
	}
	return cur
}

func valueMatches(v any, op string, l literal) bool {
	switch x := v.(type) {
	case float64:
		if l.kind != "num" {
			return false
		}
		return compareNum(x, op, l.n)
	case string:
		if l.kind == "num" {
			return false
		}
		switch op {
		case "=":
			return l.equalsString(x)
		case "!=":
			return !l.equalsString(x)
		}
	}
	return false
}

type jnode func(root any) bool

type jparser struct {
	toks []tok
	i    int
}

func (p *jparser) peek() tok {
	if p.i < len(p.toks) {
		return p.toks[p.i]
	}
	return tok{}
}

func (p *jparser) next() tok {
	t := p.peek()
	p.i++
	return t
}

func parseJSONPattern(s string) (func(string) bool, error) {
	if !strings.HasSuffix(s, "}") {
		return nil, fmt.Errorf("a JSON pattern must end with }")
	}
	toks, err := lex(s[1:len(s)-1], true)
	if err != nil {
		return nil, err
	}
	p := &jparser{toks: toks}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.i < len(p.toks) {
		return nil, fmt.Errorf("unexpected %q in the JSON pattern", p.peek().text)
	}
	return func(msg string) bool {
		var root any
		if err := json.Unmarshal([]byte(msg), &root); err != nil {
			return false
		}
		return n(root)
	}, nil
}

func (p *jparser) or() (jnode, error) {
	l, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == "||" {
		p.next()
		r, err := p.and()
		if err != nil {
			return nil, err
		}
		a, b := l, r
		l = func(root any) bool { return a(root) || b(root) }
	}
	return l, nil
}

func (p *jparser) and() (jnode, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == "&&" {
		p.next()
		r, err := p.unary()
		if err != nil {
			return nil, err
		}
		a, b := l, r
		l = func(root any) bool { return a(root) && b(root) }
	}
	return l, nil
}

func (p *jparser) unary() (jnode, error) {
	t := p.next()
	switch t.kind {
	case "(":
		n, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.next().kind != ")" {
			return nil, fmt.Errorf("a ( in the JSON pattern isn't closed")
		}
		return n, nil
	case "sel":
		return p.condition(t.text)
	case "":
		return nil, fmt.Errorf("the JSON pattern ends early")
	}
	return nil, fmt.Errorf("expected a property like $.name, found %q", t.text)
}

func (p *jparser) condition(sel string) (jnode, error) {
	steps, err := parseSelector(sel)
	if err != nil {
		return nil, err
	}
	t := p.next()
	switch {
	case t.kind == "op":
		v := p.next()
		l, err := newLiteral(v)
		if err != nil {
			return nil, fmt.Errorf("after %s %s: %v", sel, t.text, err)
		}
		if l.kind != "num" && t.text != "=" && t.text != "!=" {
			return nil, fmt.Errorf("%s %s: text can only be compared with = or !=", sel, t.text)
		}
		op := t.text
		return func(root any) bool {
			for _, v := range resolve(root, steps) {
				if valueMatches(v, op, l) {
					return true
				}
			}
			return false
		}, nil
	case isKeyword(t, "EXISTS"):
		return func(root any) bool { return len(resolve(root, steps)) > 0 }, nil
	case isKeyword(t, "NOT"):
		n := p.next()
		if isKeyword(n, "EXISTS") {
			return func(root any) bool { return len(resolve(root, steps)) == 0 }, nil
		}
		if isKeyword(n, "IN") {
			in, err := p.inList(steps)
			if err != nil {
				return nil, err
			}
			return func(root any) bool { return !in(root) }, nil
		}
		return nil, fmt.Errorf("after %s NOT, expected EXISTS or IN", sel)
	case isKeyword(t, "IN"):
		return p.inList(steps)
	case isKeyword(t, "IS"):
		k := p.next()
		var want func(any) bool
		switch {
		case isKeyword(k, "NULL"):
			want = func(v any) bool { return v == nil }
		case isKeyword(k, "TRUE"):
			want = func(v any) bool { return v == true }
		case isKeyword(k, "FALSE"):
			want = func(v any) bool { return v == false }
		default:
			return nil, fmt.Errorf("after %s IS, expected NULL, TRUE or FALSE", sel)
		}
		return func(root any) bool {
			for _, v := range resolve(root, steps) {
				if want(v) {
					return true
				}
			}
			return false
		}, nil
	}
	return nil, fmt.Errorf("after %s, expected a comparison like = \"x\" or > 5, EXISTS, IS or IN", sel)
}

func (p *jparser) inList(steps []pathStep) (jnode, error) {
	if p.next().kind != "[" {
		return nil, fmt.Errorf("IN needs a list like [\"a\", \"b\"]")
	}
	var lits []literal
	for {
		l, err := newLiteral(p.next())
		if err != nil {
			return nil, fmt.Errorf("in the IN list: %v", err)
		}
		lits = append(lits, l)
		switch p.next().kind {
		case ",":
			continue
		case "]":
			return func(root any) bool {
				for _, v := range resolve(root, steps) {
					for _, l := range lits {
						if valueMatches(v, "=", l) {
							return true
						}
					}
				}
				return false
			}, nil
		}
		return nil, fmt.Errorf("the IN list needs , between values and ] at the end")
	}
}

// --- space-delimited patterns ---

type fieldSpec struct {
	name string
	cond func(fields map[string]string) bool // nil: just names the field
}

func parseDelimitedPattern(s string) (func(string) bool, error) {
	if !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("a space-delimited pattern must end with ]")
	}
	toks, err := lex(s[1:len(s)-1], false)
	if err != nil {
		return nil, err
	}
	var items [][]tok
	cur := []tok{}
	for _, t := range toks {
		if t.kind == "," {
			items = append(items, cur)
			cur = []tok{}
			continue
		}
		cur = append(cur, t)
	}
	items = append(items, cur)

	var specs []fieldSpec
	ellipsis := -1
	for _, it := range items {
		if len(it) == 0 {
			return nil, fmt.Errorf("a field in the pattern is empty; name it or use ...")
		}
		if len(it) == 1 && it[0].kind == "word" && it[0].text == "..." {
			if ellipsis >= 0 {
				return nil, fmt.Errorf("a pattern can have only one ...")
			}
			ellipsis = len(specs)
			specs = append(specs, fieldSpec{})
			continue
		}
		fs, err := parseFieldItem(it)
		if err != nil {
			return nil, err
		}
		specs = append(specs, fs)
	}

	return func(msg string) bool {
		fields := splitFields(msg)
		named := len(specs)
		if ellipsis >= 0 {
			named--
			if len(fields) < named {
				return false
			}
		} else if len(fields) != named {
			return false
		}
		values := map[string]string{}
		for i, sp := range specs {
			switch {
			case i == ellipsis:
			case ellipsis >= 0 && i > ellipsis:
				values[sp.name] = fields[len(fields)-(len(specs)-i)]
			default:
				values[sp.name] = fields[i]
			}
		}
		for i, sp := range specs {
			if i != ellipsis && sp.cond != nil && !sp.cond(values) {
				return false
			}
		}
		return true
	}, nil
}

// splitFields cuts a log line on whitespace, keeping "quoted" and [bracketed]
// stretches as single fields without their delimiters.
func splitFields(msg string) []string {
	var out []string
	i := 0
	for i < len(msg) {
		c := msg[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '"' || c == '[':
			closer := byte('"')
			if c == '[' {
				closer = ']'
			}
			if j := strings.IndexByte(msg[i+1:], closer); j >= 0 {
				out = append(out, msg[i+1:i+1+j])
				i += j + 2
				continue
			}
			fallthrough
		default:
			j := i
			for j < len(msg) && !strings.ContainsRune(" \t\n\r", rune(msg[j])) {
				j++
			}
			out = append(out, msg[i:j])
			i = j
		}
	}
	return out
}

// parseFieldItem reads one comma-separated item: a bare name, or conditions
// on one name joined with && and ||.
func parseFieldItem(it []tok) (fieldSpec, error) {
	if len(it) == 1 && it[0].kind == "word" {
		return fieldSpec{name: it[0].text}, nil
	}
	name := ""
	pos := 0
	var parseOr func() (func(map[string]string) bool, error)
	parseCond := func() (func(map[string]string) bool, error) {
		if pos >= len(it) {
			return nil, fmt.Errorf("a condition ends early")
		}
		if it[pos].kind == "(" {
			pos++
			n, err := parseOr()
			if err != nil {
				return nil, err
			}
			if pos >= len(it) || it[pos].kind != ")" {
				return nil, fmt.Errorf("a ( in the pattern isn't closed")
			}
			pos++
			return n, nil
		}
		if pos+2 >= len(it) || it[pos].kind != "word" || it[pos+1].kind != "op" {
			return nil, fmt.Errorf("expected a condition like status = 404")
		}
		field, op := it[pos].text, it[pos+1].text
		if name == "" {
			name = field
		} else if name != field {
			return nil, fmt.Errorf("one field position can only be tested by its own name, found %s and %s", name, field)
		}
		l, err := newLiteral(it[pos+2])
		if err != nil {
			return nil, fmt.Errorf("after %s %s: %v", field, op, err)
		}
		pos += 3
		if l.kind != "num" && op != "=" && op != "!=" {
			return nil, fmt.Errorf("%s %s: text can only be compared with = or !=", field, op)
		}
		return func(v map[string]string) bool {
			raw, ok := v[field]
			if !ok {
				return false
			}
			if l.kind == "num" {
				n, err := strconv.ParseFloat(raw, 64)
				if err != nil {
					return op == "!="
				}
				return compareNum(n, op, l.n)
			}
			if op == "=" {
				return l.equalsString(raw)
			}
			return !l.equalsString(raw)
		}, nil
	}
	parseAnd := func() (func(map[string]string) bool, error) {
		l, err := parseCond()
		if err != nil {
			return nil, err
		}
		for pos < len(it) && it[pos].kind == "&&" {
			pos++
			r, err := parseCond()
			if err != nil {
				return nil, err
			}
			a, b := l, r
			l = func(v map[string]string) bool { return a(v) && b(v) }
		}
		return l, nil
	}
	parseOr = func() (func(map[string]string) bool, error) {
		l, err := parseAnd()
		if err != nil {
			return nil, err
		}
		for pos < len(it) && it[pos].kind == "||" {
			pos++
			r, err := parseAnd()
			if err != nil {
				return nil, err
			}
			a, b := l, r
			l = func(v map[string]string) bool { return a(v) || b(v) }
		}
		return l, nil
	}
	cond, err := parseOr()
	if err != nil {
		return fieldSpec{}, err
	}
	if pos != len(it) {
		return fieldSpec{}, fmt.Errorf("unexpected %q in the pattern", it[pos].text)
	}
	return fieldSpec{name: name, cond: cond}, nil
}

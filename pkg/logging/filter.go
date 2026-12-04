package logging

// The Logging query language, as filters on sinks, exclusions, metrics and
// ListLogEntries use it: comparisons (= != < <= > >= : =~ !~) on entry
// fields, AND (or adjacency), OR, NOT (or -), parentheses, value lists
// (severity=(ERROR OR CRITICAL)), bare words that match anywhere, and the
// functions log_id, SEARCH and source. Comparisons ignore case, except regular
// expressions, as in Cloud Logging.

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// filter is a parsed query; nil matches everything.
type filter interface {
	match(e map[string]any) bool
}

type andFilter []filter
type orFilter []filter
type notFilter struct{ f filter }

func (f andFilter) match(e map[string]any) bool {
	for _, x := range f {
		if !x.match(e) {
			return false
		}
	}
	return true
}

func (f orFilter) match(e map[string]any) bool {
	for _, x := range f {
		if x.match(e) {
			return true
		}
	}
	return false
}

func (f notFilter) match(e map[string]any) bool { return !f.f.match(e) }

// compare is PATH OP VALUE. A value list compares each value and combines
// them with its operator. A value function (Cloud Monitoring's
// starts_with("…") and the like) is fn, with values its arguments.
type compare struct {
	path   []string
	op     string
	values []string
	all    bool // the list was joined with AND
	re     []*regexp.Regexp
	fn     string
}

// valueFunctions are the functions a comparison's value can be, as Cloud
// Monitoring filters write them. They compare exactly, keeping case.
var valueFunctions = map[string]bool{"starts_with": true, "ends_with": true, "has_substring": true, "one_of": true, "monitoring.regex.full_match": true}

// Filter is a parsed query in the Logging query language, whose syntax
// Cloud Monitoring's filters share.
type Filter struct{ f filter }

// ParseFilter parses a query. An empty one matches everything.
func ParseFilter(q string) (Filter, error) {
	f, err := parseFilter(q)
	return Filter{f}, err
}

// Match reports whether a value (an entry, a time series, as JSON-like
// maps) matches.
func (f Filter) Match(v map[string]any) bool { return f.f == nil || f.f.match(v) }

// global matches a value anywhere in the entry, as a bare word or SEARCH
// does.
type global struct{ value string }

// sourceFilter is source("projects/P"), which log views use: entries
// written in that project.
type sourceFilter struct{ resource string }

func (f sourceFilter) match(e map[string]any) bool {
	name, _ := e["logName"].(string)
	return strings.HasPrefix(name, strings.TrimSuffix(f.resource, "/")+"/logs/")
}

// logID is log_id("ID").
type logID struct{ id string }

func (f global) match(e map[string]any) bool {
	v := strings.ToLower(f.value)
	found := false
	walk(e, func(s string) {
		if strings.Contains(strings.ToLower(s), v) {
			found = true
		}
	})
	return found
}

func (f logID) match(e map[string]any) bool {
	name, _ := e["logName"].(string)
	i := strings.Index(name, "/logs/")
	if i < 0 {
		return false
	}
	id, err := url.PathUnescape(name[i+len("/logs/"):])
	return err == nil && strings.EqualFold(id, f.id)
}

// walk calls fn with every string and number under v.
func walk(v any, fn func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for _, y := range x {
			walk(y, fn)
		}
	case []any:
		for _, y := range x {
			walk(y, fn)
		}
	case string:
		fn(x)
	case float64:
		fn(strconv.FormatFloat(x, 'f', -1, 64))
	case bool:
		fn(strconv.FormatBool(x))
	}
}

// lookup finds a path's values in an entry. Field names may be written in
// snake_case or camelCase; map keys (labels, jsonPayload) are exact.
func lookup(v any, path []string) []any {
	if len(path) == 0 {
		if arr, ok := v.([]any); ok {
			return arr
		}
		return []any{v}
	}
	switch x := v.(type) {
	case map[string]any:
		y, ok := x[path[0]]
		if !ok {
			y, ok = x[camel(path[0])]
		}
		if !ok {
			return nil
		}
		return lookup(y, path[1:])
	case []any:
		var out []any
		for _, y := range x {
			out = append(out, lookup(y, path)...)
		}
		return out
	}
	return nil
}

func camel(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// severities orders LogSeverity names.
var severities = map[string]float64{
	"DEFAULT": 0, "DEBUG": 100, "INFO": 200, "NOTICE": 300, "WARNING": 400,
	"ERROR": 500, "CRITICAL": 600, "ALERT": 700, "EMERGENCY": 800,
}

func (f compare) match(e map[string]any) bool {
	vals := lookup(e, f.path)
	if f.op == ":" && len(f.values) == 1 && f.values[0] == "*" && f.re == nil {
		return len(vals) > 0
	}
	if f.op == "!=" {
		return !compare{f.path, "=", f.values, f.all, f.re, f.fn}.match(e)
	}
	if f.op == "!~" {
		return !compare{f.path, "=~", f.values, f.all, f.re, f.fn}.match(e)
	}
	for _, v := range vals {
		// A map or list compares its contents.
		var leaves []string
		walk(v, func(s string) { leaves = append(leaves, s) })
		for _, leaf := range leaves {
			if f.matchValue(leaf) {
				return true
			}
		}
	}
	return false
}

func (f compare) matchValue(have string) bool {
	switch f.fn {
	case "starts_with":
		return strings.HasPrefix(have, f.values[0])
	case "ends_with":
		return strings.HasSuffix(have, f.values[0])
	case "has_substring":
		return strings.Contains(have, f.values[0])
	case "one_of":
		for _, v := range f.values {
			if have == v {
				return true
			}
		}
		return false
	case "monitoring.regex.full_match":
		return f.re[0].MatchString(have)
	}
	one := func(i int) bool {
		if f.op == "=~" {
			return f.re[i].MatchString(have)
		}
		return compareOne(f.path, f.op, have, f.values[i])
	}
	if f.all {
		for i := range f.values {
			if !one(i) {
				return false
			}
		}
		return true
	}
	for i := range f.values {
		if one(i) {
			return true
		}
	}
	return false
}

// compareOne compares a field's value with a query value: as severities,
// times or numbers when both are, otherwise as strings, ignoring case.
func compareOne(path []string, op, have, want string) bool {
	last := path[len(path)-1]
	var c int
	switch {
	case op == ":":
		return strings.Contains(strings.ToLower(have), strings.ToLower(want))
	case strings.EqualFold(last, "severity"):
		h, hok := severityValue(have)
		w, wok := severityValue(want)
		if !hok || !wok {
			return false
		}
		c = cmpFloat(h, w)
	case strings.EqualFold(last, "timestamp") || strings.EqualFold(last, "receiveTimestamp") || last == "receive_timestamp":
		h, herr := time.Parse(time.RFC3339Nano, have)
		w, werr := parseQueryTime(want)
		if herr != nil || werr != nil {
			return false
		}
		c = h.Compare(w)
	default:
		h, herr := strconv.ParseFloat(have, 64)
		w, werr := strconv.ParseFloat(want, 64)
		if herr == nil && werr == nil {
			c = cmpFloat(h, w)
		} else {
			c = strings.Compare(strings.ToLower(have), strings.ToLower(want))
		}
	}
	switch op {
	case "=":
		return c == 0
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	case ">=":
		return c >= 0
	}
	return false
}

func severityValue(s string) (float64, bool) {
	if v, ok := severities[strings.ToUpper(s)]; ok {
		return v, true
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

// parseQueryTime reads a time in a query: RFC 3339, or a date.
func parseQueryTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ---- Parsing ----

type token struct {
	kind string // "(", ")", "op", "str" (quoted), "word", "path"
	text string
	path []string
}

var ops = []string{"!=", "<=", ">=", "=~", "!~", "=", "<", ">", ":"}

func tokenize(q string) ([]token, error) {
	var out []token
	r := []rune(q)
	i := 0
	readString := func() (string, error) {
		var b strings.Builder
		i++ // opening quote
		for i < len(r) {
			switch r[i] {
			case '\\':
				if i+1 < len(r) {
					i++
					switch r[i] {
					case 'n':
						b.WriteRune('\n')
					case 't':
						b.WriteRune('\t')
					default:
						b.WriteRune(r[i])
					}
				}
			case '"':
				i++
				return b.String(), nil
			default:
				b.WriteRune(r[i])
			}
			i++
		}
		return "", fmt.Errorf("a quoted string isn't closed")
	}
	for i < len(r) {
		c := r[i]
		switch {
		case unicode.IsSpace(c):
			i++
		case c == '(' || c == ')':
			out = append(out, token{kind: string(c)})
			i++
		case c == '"':
			s, err := readString()
			if err != nil {
				return nil, err
			}
			out = append(out, token{kind: "str", text: s})
		default:
			if op := opAt(r, i); op != "" {
				out = append(out, token{kind: "op", text: op})
				i += len(op)
				continue
			}
			// A word, or a path whose segments may be quoted:
			// labels."run.googleapis.com/task_index".
			var segs []string
			var cur strings.Builder
			quoted := false
			for i < len(r) {
				c := r[i]
				if c == '"' && cur.Len() == 0 && len(segs) > 0 {
					s, err := readString()
					if err != nil {
						return nil, err
					}
					cur.WriteString(s)
					quoted = true
					continue
				}
				if unicode.IsSpace(c) || c == '(' || c == ')' || c == '"' || opAt(r, i) != "" {
					break
				}
				if c == '.' {
					segs = append(segs, cur.String())
					cur.Reset()
					i++
					continue
				}
				cur.WriteRune(c)
				i++
			}
			segs = append(segs, cur.String())
			text := strings.Join(segs, ".")
			if quoted {
				out = append(out, token{kind: "path", text: text, path: segs})
			} else {
				out = append(out, token{kind: "word", text: text, path: segs})
			}
		}
	}
	return out, nil
}

func opAt(r []rune, i int) string {
	for _, op := range ops {
		if i+len(op) <= len(r) && string(r[i:i+len(op)]) == op {
			return op
		}
	}
	return ""
}

type parser struct {
	toks []token
	pos  int
}

func (p *parser) peek() *token {
	if p.pos < len(p.toks) {
		return &p.toks[p.pos]
	}
	return nil
}

func (p *parser) peekAt(n int) *token {
	if p.pos+n < len(p.toks) {
		return &p.toks[p.pos+n]
	}
	return nil
}

func (p *parser) keyword(k string) bool {
	t := p.peek()
	return t != nil && t.kind == "word" && t.text == k
}

// parseFilter parses a query. An empty one is nil, which matches
// everything.
func parseFilter(q string) (filter, error) {
	toks, err := tokenize(q)
	if err != nil {
		return nil, fmt.Errorf("Invalid filter: %s.", err)
	}
	if len(toks) == 0 {
		return nil, nil
	}
	p := &parser{toks: toks}
	f, err := p.or()
	if err != nil {
		return nil, fmt.Errorf("Invalid filter %q: %s.", q, err)
	}
	if t := p.peek(); t != nil {
		return nil, fmt.Errorf("Invalid filter %q: unexpected %q.", q, tokenText(*t))
	}
	return f, nil
}

func tokenText(t token) string {
	if t.kind == "(" || t.kind == ")" {
		return t.kind
	}
	return t.text
}

func (p *parser) or() (filter, error) {
	var parts orFilter
	for {
		f, err := p.and()
		if err != nil {
			return nil, err
		}
		parts = append(parts, f)
		if !p.keyword("OR") {
			break
		}
		p.pos++
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return parts, nil
}

func (p *parser) and() (filter, error) {
	var parts andFilter
	for {
		f, err := p.unary()
		if err != nil {
			return nil, err
		}
		parts = append(parts, f)
		if p.keyword("AND") {
			p.pos++
			continue
		}
		t := p.peek()
		if t == nil || t.kind == ")" || p.keyword("OR") {
			break
		}
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return parts, nil
}

func (p *parser) unary() (filter, error) {
	t := p.peek()
	if t == nil {
		return nil, fmt.Errorf("it ends where a condition should be")
	}
	if p.keyword("NOT") {
		p.pos++
		f, err := p.unary()
		return notFilter{f}, err
	}
	if t.kind == "word" && t.text == "-" {
		p.pos++ // -( … )
		f, err := p.unary()
		return notFilter{f}, err
	}
	if t.kind == "word" && strings.HasPrefix(t.text, "-") && len(t.text) > 1 {
		// -FIELD... negates; split the minus off.
		t.text = t.text[1:]
		t.path[0] = t.path[0][1:]
		f, err := p.unary()
		return notFilter{f}, err
	}
	return p.primary()
}

func (p *parser) primary() (filter, error) {
	t := p.peek()
	switch t.kind {
	case "(":
		p.pos++
		f, err := p.or()
		if err != nil {
			return nil, err
		}
		if c := p.peek(); c == nil || c.kind != ")" {
			return nil, fmt.Errorf("a parenthesis isn't closed")
		}
		p.pos++
		return f, nil
	case ")":
		return nil, fmt.Errorf("unexpected )")
	case "op":
		return nil, fmt.Errorf("unexpected %q", t.text)
	case "str":
		p.pos++
		return global{t.text}, nil
	}
	p.pos++
	// A function call: log_id("…"), SEARCH("…").
	if t.kind == "word" && len(t.path) == 1 {
		if open := p.peek(); open != nil && open.kind == "(" {
			name := strings.ToLower(t.text)
			p.pos++
			arg := p.peek()
			if arg == nil || (arg.kind != "str" && arg.kind != "word") {
				return nil, fmt.Errorf("%s takes a quoted argument", t.text)
			}
			p.pos++
			if c := p.peek(); c == nil || c.kind != ")" {
				return nil, fmt.Errorf("%s takes one argument", t.text)
			}
			p.pos++
			switch name {
			case "log_id":
				return logID{arg.text}, nil
			case "search":
				return global{arg.text}, nil
			case "source":
				return sourceFilter{arg.text}, nil
			}
			return nil, fmt.Errorf("the function %s isn't emulated", t.text)
		}
	}
	op := p.peek()
	if op == nil || op.kind != "op" {
		return global{t.text}, nil // a bare word
	}
	p.pos++
	c := compare{path: t.path, op: op.text}
	v := p.peek()
	if v == nil {
		return nil, fmt.Errorf("%s%s needs a value", t.text, op.text)
	}
	if v.kind == "(" {
		p.pos++
		for {
			x := p.peek()
			if x == nil || (x.kind != "str" && x.kind != "word") {
				return nil, fmt.Errorf("a value list takes values joined by OR or AND")
			}
			c.values = append(c.values, x.text)
			p.pos++
			if p.keyword("OR") || p.keyword("AND") {
				c.all = p.peek().text == "AND"
				p.pos++
				continue
			}
			if x := p.peek(); x != nil && x.kind == ")" {
				p.pos++
				break
			}
			return nil, fmt.Errorf("a value list isn't closed")
		}
	} else if next := p.peekAt(1); v.kind == "word" && next != nil && next.kind == "(" {
		// A value function: starts_with("…"), one_of("a", "b").
		if !valueFunctions[v.text] {
			return nil, fmt.Errorf("the function %s isn't emulated", v.text)
		}
		if c.op != "=" && c.op != "!=" {
			return nil, fmt.Errorf("%s works with = and !=, not %s", v.text, c.op)
		}
		c.fn = v.text
		p.pos += 2
		for {
			x := p.peek()
			if x == nil {
				return nil, fmt.Errorf("%s( isn't closed", v.text)
			}
			p.pos++
			if x.kind == ")" {
				break
			}
			if x.kind == "word" && strings.Trim(x.text, ",") == "" {
				continue // the commas between arguments
			}
			if x.kind != "str" && x.kind != "word" {
				return nil, fmt.Errorf("%s takes quoted arguments", v.text)
			}
			c.values = append(c.values, strings.TrimRight(x.text, ","))
		}
		if len(c.values) == 0 || (c.fn != "one_of" && len(c.values) != 1) {
			return nil, fmt.Errorf("%s takes one argument (one_of takes several)", v.text)
		}
		if c.fn == "monitoring.regex.full_match" {
			re, err := regexp.Compile("^(?:" + c.values[0] + ")$")
			if err != nil {
				return nil, fmt.Errorf("invalid regular expression %q", c.values[0])
			}
			c.re = []*regexp.Regexp{re}
		}
		return c, nil
	} else if v.kind == "str" || v.kind == "word" {
		c.values = []string{v.text}
		p.pos++
	} else {
		return nil, fmt.Errorf("%s%s needs a value", t.text, op.text)
	}
	if c.op == "=~" || c.op == "!~" {
		for _, s := range c.values {
			re, err := regexp.Compile(s)
			if err != nil {
				return nil, fmt.Errorf("invalid regular expression %q", s)
			}
			c.re = append(c.re, re)
		}
	}
	return c, nil
}

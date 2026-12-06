package secretmanager

// Secret Manager's list filters
// (https://cloud.google.com/secret-manager/docs/filtering), as a parser and
// matcher with no I/O.
//
//	expression  = sequence { "AND" sequence }
//	sequence    = alternative { alternative }          a space is AND
//	alternative = term { "OR" term }                   OR binds tighter than AND
//	term        = [ "NOT" | "-" ] ( "(" expression ")" | comparison )
//	comparison  = field operator value
//	operator    = ":" | "=" | "!=" | "<" | "<=" | ">" | ">="
//	value       = word | "quoted string" | "(" value { ("AND"|"OR") value } ")"
//
// ":" is a case-insensitive substring match, and field:* means the field is
// set. The REST API has no regular expressions, so gcp-local has none.

import (
	"fmt"
	"strings"
	"time"
)

// Kind is the type of a field's values.
type Kind int

const (
	String Kind = iota
	Timestamp
	Duration
)

// Value is a field's value on a resource.
type Value struct {
	Kind Kind
	S    string
	T    time.Time
	D    time.Duration
}

// Resource is what a filter is matched against.
type Resource interface {
	// Field returns a field's value by dotted path ("labels.env"), and
	// whether the resource sets it.
	Field(path string) (Value, bool)
}

// Schema lists a resource's filterable fields.
type Schema struct {
	Fields   map[string]Kind // exact paths
	Prefixes map[string]Kind // "labels." for every label
}

func (s Schema) kind(path string) (Kind, bool) {
	if k, ok := s.Fields[path]; ok {
		return k, true
	}
	for p, k := range s.Prefixes {
		if strings.HasPrefix(path, p) && len(path) > len(p) {
			return k, true
		}
	}
	return 0, false
}

// Filter is a parsed filter. The nil Filter matches everything.
type Filter struct{ root node }

type node interface{ eval(Resource) bool }

type (
	andNode []node
	orNode  []node
	notNode struct{ n node }
	cmpNode struct {
		field string
		op    string
		kind  Kind
		str   string
		t     time.Time
		d     time.Duration
	}
)

func (a andNode) eval(r Resource) bool {
	for _, n := range a {
		if !n.eval(r) {
			return false
		}
	}
	return true
}

func (o orNode) eval(r Resource) bool {
	for _, n := range o {
		if n.eval(r) {
			return true
		}
	}
	return false
}

func (n notNode) eval(r Resource) bool { return !n.n.eval(r) }

func (c *cmpNode) eval(r Resource) bool {
	v, set := r.Field(c.field)
	if c.op == ":" {
		if c.str == "*" {
			return set
		}
		return set && strings.Contains(strings.ToLower(v.S), strings.ToLower(c.str))
	}
	if !set {
		return c.op == "!="
	}
	cmp := 0
	switch c.kind {
	case Timestamp:
		cmp = v.T.Compare(c.t)
	case Duration:
		switch {
		case v.D < c.d:
			cmp = -1
		case v.D > c.d:
			cmp = 1
		}
	default:
		cmp = strings.Compare(v.S, c.str)
	}
	switch c.op {
	case "=":
		return cmp == 0
	case "!=":
		return cmp != 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	default:
		return cmp >= 0
	}
}

// Match reports whether the resource passes the filter.
func (f *Filter) Match(r Resource) bool {
	return f == nil || f.root.eval(r)
}

// ParseFilter parses a filter for the resource a schema describes. An empty
// filter parses to nil, which matches everything.
func ParseFilter(text string, schema Schema) (*Filter, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	p := &parser{in: text, schema: schema}
	n, err := p.expression()
	if err != nil {
		return nil, fmt.Errorf("invalid filter %q: %v", text, err)
	}
	p.space()
	if p.pos < len(p.in) {
		return nil, fmt.Errorf("invalid filter %q: unexpected %q at position %d", text, p.in[p.pos:], p.pos+1)
	}
	return &Filter{n}, nil
}

type parser struct {
	in     string
	pos    int
	schema Schema
}

func (p *parser) space() {
	for p.pos < len(p.in) && (p.in[p.pos] == ' ' || p.in[p.pos] == '\t' || p.in[p.pos] == '\n') {
		p.pos++
	}
}

// keyword consumes an upper-case word (AND, OR, NOT) if it's next.
func (p *parser) keyword(w string) bool {
	p.space()
	end := p.pos + len(w)
	if !strings.HasPrefix(p.in[p.pos:], w) || end >= len(p.in) || (p.in[end] != ' ' && p.in[end] != '(' && p.in[end] != '\t') {
		return false
	}
	p.pos = end
	return true
}

func (p *parser) expression() (node, error) {
	var parts andNode
	for {
		n, err := p.alternative()
		if err != nil {
			return nil, err
		}
		parts = append(parts, n)
		if p.keyword("AND") {
			continue
		}
		p.space()
		if p.pos >= len(p.in) || p.in[p.pos] == ')' {
			break
		}
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return parts, nil
}

func (p *parser) alternative() (node, error) {
	var parts orNode
	for {
		n, err := p.term()
		if err != nil {
			return nil, err
		}
		parts = append(parts, n)
		if !p.keyword("OR") {
			break
		}
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return parts, nil
}

func (p *parser) term() (node, error) {
	p.space()
	if p.pos >= len(p.in) {
		return nil, fmt.Errorf("the filter ends where a condition should be")
	}
	if p.keyword("NOT") {
		n, err := p.term()
		return notNode{n}, err
	}
	if p.in[p.pos] == '-' {
		p.pos++
		n, err := p.term()
		return notNode{n}, err
	}
	if p.in[p.pos] == '(' {
		p.pos++
		n, err := p.expression()
		if err != nil {
			return nil, err
		}
		p.space()
		if p.pos >= len(p.in) || p.in[p.pos] != ')' {
			return nil, fmt.Errorf("missing )")
		}
		p.pos++
		return n, nil
	}
	return p.comparison()
}

func (p *parser) comparison() (node, error) {
	start := p.pos
	for p.pos < len(p.in) && !strings.ContainsRune(" \t\n:=!<>()\"", rune(p.in[p.pos])) {
		p.pos++
	}
	field := p.in[start:p.pos]
	if field == "" {
		return nil, fmt.Errorf("expected a field name at position %d", start+1)
	}
	kind, ok := p.schema.kind(field)
	if !ok {
		return nil, fmt.Errorf("unknown field %q", field)
	}
	p.space()
	op := ""
	for _, candidate := range []string{"!=", "<=", ">=", "=", "<", ">", ":"} {
		if strings.HasPrefix(p.in[p.pos:], candidate) {
			op = candidate
			break
		}
	}
	if op == "" {
		return nil, fmt.Errorf("expected an operator (: = != < <= > >=) after %s", field)
	}
	p.pos += len(op)
	p.space()
	if p.pos < len(p.in) && p.in[p.pos] == '(' {
		p.pos++
		n, err := p.valueGroup(field, op, kind)
		if err != nil {
			return nil, err
		}
		return n, nil
	}
	return p.value(field, op, kind)
}

// valueGroup parses state:(A OR B), after its "(".
func (p *parser) valueGroup(field, op string, kind Kind) (node, error) {
	var ands andNode
	var ors orNode
	for {
		n, err := p.value(field, op, kind)
		if err != nil {
			return nil, err
		}
		ors = append(ors, n)
		switch {
		case p.keyword("OR"):
		case p.keyword("AND"):
			ands = append(ands, orOf(ors))
			ors = nil
		default:
			p.space()
			if p.pos >= len(p.in) || p.in[p.pos] != ')' {
				return nil, fmt.Errorf("missing ) after the values of %s", field)
			}
			p.pos++
			ands = append(ands, orOf(ors))
			if len(ands) == 1 {
				return ands[0], nil
			}
			return ands, nil
		}
	}
}

func orOf(o orNode) node {
	if len(o) == 1 {
		return o[0]
	}
	return o
}

func (p *parser) value(field, op string, kind Kind) (node, error) {
	p.space()
	var raw string
	switch {
	case p.pos >= len(p.in):
		return nil, fmt.Errorf("expected a value after %s%s", field, op)
	case p.in[p.pos] == '"':
		p.pos++
		var b strings.Builder
		for {
			if p.pos >= len(p.in) {
				return nil, fmt.Errorf("unterminated quote")
			}
			c := p.in[p.pos]
			p.pos++
			if c == '"' {
				break
			}
			if c == '\\' && p.pos < len(p.in) {
				c = p.in[p.pos]
				p.pos++
			}
			b.WriteByte(c)
		}
		raw = b.String()
	default:
		start := p.pos
		for p.pos < len(p.in) && !strings.ContainsRune(" \t\n)", rune(p.in[p.pos])) {
			p.pos++
		}
		raw = p.in[start:p.pos]
		if raw == "" {
			return nil, fmt.Errorf("expected a value after %s%s", field, op)
		}
	}
	c := &cmpNode{field: field, op: op, kind: kind, str: raw}
	if op == ":" {
		return c, nil
	}
	switch kind {
	case Timestamp:
		t, err := parseTime(raw)
		if err != nil {
			return nil, fmt.Errorf("%s needs a timestamp like 2021-01-01T06:00:00Z, got %q", field, raw)
		}
		c.t = t
	case Duration:
		d, err := parseSeconds(raw)
		if err != nil {
			return nil, fmt.Errorf("%s needs a duration in seconds like 259200s, got %q", field, raw)
		}
		c.d = d
	}
	return c, nil
}

func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

func parseSeconds(s string) (time.Duration, error) {
	if !strings.HasSuffix(s, "s") {
		return 0, fmt.Errorf("no s suffix")
	}
	d, err := time.ParseDuration(s)
	return d, err
}

// SecretSchema and VersionSchema are the fields a list filter can use.
var (
	SecretSchema = Schema{
		Fields: map[string]Kind{
			"name": String, "create_time": Timestamp, "expire_time": Timestamp, "etag": String,
			"rotation.next_rotation_time": Timestamp, "rotation.rotation_period": Duration,
			"version_destroy_ttl": Duration, "topics.name": String,
			"replication.automatic": String, "replication.user_managed": String,
		},
		Prefixes: map[string]Kind{"labels.": String, "annotations.": String, "version_aliases.": String, "tags.": String},
	}
	VersionSchema = Schema{Fields: map[string]Kind{
		"name": String, "create_time": Timestamp, "destroy_time": Timestamp, "scheduled_destroy_time": Timestamp,
		"state": String, "etag": String,
	}}
)

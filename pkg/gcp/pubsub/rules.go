package pubsub

// Pure rules of the Pub/Sub API, kept free of I/O so they can be unit-tested.

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// ---- Names ----

// resourceIDPattern is the rule for topic and subscription IDs: 3 to 255
// characters, starting with a letter, from letters, digits and -_.~+%.
var resourceIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9\-_.~+%]{2,254}$`)

// parseName splits "projects/{project}/{kind}/{id}" and validates it.
func parseName(name, kind string) (project, id string, err error) {
	parts := strings.Split(name, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != kind {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid resource name given (name=%s). Refer to https://cloud.google.com/pubsub/docs/pubsub-basics#resource_names for more information.", name)
	}
	project, id = parts[1], parts[3]
	if gcplocal.ValidateProjectID(project) != nil {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid project ID in resource name (name=%s).", name)
	}
	if !resourceIDPattern.MatchString(id) || strings.HasPrefix(id, "goog") {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid resource name given (name=%s). Refer to https://cloud.google.com/pubsub/docs/pubsub-basics#resource_names for more information.", name)
	}
	return project, id, nil
}

// parseProject reads "projects/{project}".
func parseProject(name string) (string, error) {
	p, ok := strings.CutPrefix(name, "projects/")
	if !ok || gcplocal.ValidateProjectID(p) != nil {
		return "", status.Errorf(codes.InvalidArgument, "Invalid project (project=%s).", name)
	}
	return p, nil
}

// deletedTopic is what a subscription's topic becomes when its topic is deleted.
const deletedTopic = "_deleted-topic_"

// ---- Filters ----

// filterFunc reports whether a message with these attributes passes a
// subscription filter.
type filterFunc func(attrs map[string]string) bool

// parseFilter compiles a subscription filter
// (https://cloud.google.com/pubsub/docs/subscription-message-filter):
//
//	attributes:KEY                     has the attribute
//	attributes.KEY = "v" / != "v"      attribute equals / doesn't equal
//	hasPrefix(attributes.KEY, "p")     attribute starts with p
//	NOT e, e AND e, e OR e, ( e )
//
// KEY may be a quoted string. An empty filter passes everything.
func parseFilter(src string) (filterFunc, error) {
	if strings.TrimSpace(src) == "" {
		return func(map[string]string) bool { return true }, nil
	}
	if len(src) > 256 {
		return nil, status.Error(codes.InvalidArgument, "Invalid filter: filters can be at most 256 bytes.")
	}
	toks, err := tokenize(src)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid filter: %v.", err)
	}
	p := &filterParser{toks: toks}
	f, err := p.or()
	if err == nil && p.pos < len(p.toks) {
		err = fmt.Errorf("unexpected %q", p.toks[p.pos].text)
	}
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid filter: %v.", err)
	}
	return f, nil
}

type token struct {
	kind string // "ident", "string", or the punctuation itself
	text string
}

func tokenize(src string) ([]token, error) {
	var toks []token
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case c == '"':
			var b strings.Builder
			j := i + 1
			for ; j < len(src) && src[j] != '"'; j++ {
				if src[j] == '\\' && j+1 < len(src) {
					j++
				}
				b.WriteByte(src[j])
			}
			if j >= len(src) {
				return nil, fmt.Errorf("unterminated string")
			}
			toks = append(toks, token{"string", b.String()})
			i = j + 1
		case c == '!' && i+1 < len(src) && src[i+1] == '=':
			toks = append(toks, token{"!=", "!="})
			i += 2
		case strings.ContainsRune(".:=(),-", rune(c)):
			toks = append(toks, token{string(c), string(c)})
			i++
		case c == '_' || unicode.IsLetter(rune(c)) || unicode.IsDigit(rune(c)):
			j := i
			for j < len(src) && (src[j] == '_' || src[j] == '-' || unicode.IsLetter(rune(src[j])) || unicode.IsDigit(rune(src[j]))) {
				j++
			}
			toks = append(toks, token{"ident", src[i:j]})
			i = j
		default:
			return nil, fmt.Errorf("unexpected character %q", c)
		}
	}
	return toks, nil
}

type filterParser struct {
	toks []token
	pos  int
}

func (p *filterParser) peek(kind, text string) bool {
	if p.pos >= len(p.toks) {
		return false
	}
	t := p.toks[p.pos]
	return t.kind == kind && (text == "" || t.text == text)
}

func (p *filterParser) expect(kind string) (token, error) {
	if p.pos >= len(p.toks) {
		return token{}, fmt.Errorf("expected %s at the end", kind)
	}
	t := p.toks[p.pos]
	if t.kind != kind {
		return token{}, fmt.Errorf("expected %s, got %q", kind, t.text)
	}
	p.pos++
	return t, nil
}

func (p *filterParser) or() (filterFunc, error) {
	left, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.peek("ident", "OR") {
		p.pos++
		right, err := p.and()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(a map[string]string) bool { return l(a) || right(a) }
	}
	return left, nil
}

func (p *filterParser) and() (filterFunc, error) {
	left, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.peek("ident", "AND") {
		p.pos++
		right, err := p.unary()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(a map[string]string) bool { return l(a) && right(a) }
	}
	return left, nil
}

func (p *filterParser) unary() (filterFunc, error) {
	if p.peek("ident", "NOT") || p.peek("-", "") {
		p.pos++
		inner, err := p.unary()
		if err != nil {
			return nil, err
		}
		return func(a map[string]string) bool { return !inner(a) }, nil
	}
	if p.peek("(", "") {
		p.pos++
		inner, err := p.or()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(")"); err != nil {
			return nil, err
		}
		return inner, nil
	}
	if p.peek("ident", "hasPrefix") {
		p.pos++
		if _, err := p.expect("("); err != nil {
			return nil, err
		}
		key, err := p.attributeKey(".")
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(","); err != nil {
			return nil, err
		}
		prefix, err := p.expect("string")
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(")"); err != nil {
			return nil, err
		}
		return func(a map[string]string) bool {
			v, ok := a[key]
			return ok && strings.HasPrefix(v, prefix.text)
		}, nil
	}
	return p.comparison()
}

// attributeKey reads `attributes<sep>KEY`.
func (p *filterParser) attributeKey(sep string) (string, error) {
	t, err := p.expect("ident")
	if err != nil {
		return "", err
	}
	if t.text != "attributes" {
		return "", fmt.Errorf("expected attributes, got %q", t.text)
	}
	if _, err := p.expect(sep); err != nil {
		return "", err
	}
	if p.peek("string", "") {
		key := p.toks[p.pos].text
		p.pos++
		return key, nil
	}
	key, err := p.expect("ident")
	return key.text, err
}

func (p *filterParser) comparison() (filterFunc, error) {
	if p.pos+1 < len(p.toks) && p.toks[p.pos].text == "attributes" && p.toks[p.pos+1].kind == ":" {
		key, err := p.attributeKey(":")
		if err != nil {
			return nil, err
		}
		return func(a map[string]string) bool { _, ok := a[key]; return ok }, nil
	}
	key, err := p.attributeKey(".")
	if err != nil {
		return nil, err
	}
	negate := false
	switch {
	case p.peek("=", ""):
	case p.peek("!=", ""):
		negate = true
	default:
		return nil, fmt.Errorf("expected = or != after attributes.%s", key)
	}
	p.pos++
	value, err := p.expect("string")
	if err != nil {
		return nil, err
	}
	return func(a map[string]string) bool {
		v, ok := a[key]
		return (ok && v == value.text) != negate
	}, nil
}

// ---- Delivery ----

// backoff is the delay before a nacked or expired message is redelivered:
// with a retry policy, min*2^(attempts-1) capped at max; without one, none.
func backoff(min, max time.Duration, hasPolicy bool, attempts int64) time.Duration {
	if !hasPolicy || attempts < 1 {
		return 0
	}
	if min <= 0 {
		min = 10 * time.Second
	}
	if max <= 0 {
		max = 600 * time.Second
	}
	d := min
	for i := int64(1); i < attempts && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// pending is a message waiting in a subscription, for choosing what to deliver.
type pending struct {
	MessageID   int64
	OrderingKey string
	Leased      bool // out for delivery and its ack deadline hasn't passed
	ReadyAt     time.Time
}

// deliverable picks up to max messages to deliver now, in message order. With
// ordering, a message waits while an earlier message with the same ordering
// key is still pending (leased or not yet delivered), and at most one message
// per key goes out at a time. rows must be sorted by MessageID.
func deliverable(rows []pending, now time.Time, ordered bool, max int) []int {
	var picked []int
	blocked := map[string]bool{}
	for i, r := range rows {
		if len(picked) >= max {
			break
		}
		keyed := ordered && r.OrderingKey != ""
		if keyed && blocked[r.OrderingKey] {
			continue
		}
		ready := !r.Leased && !r.ReadyAt.After(now)
		if keyed {
			blocked[r.OrderingKey] = true
		}
		if ready {
			picked = append(picked, i)
		}
	}
	return picked
}

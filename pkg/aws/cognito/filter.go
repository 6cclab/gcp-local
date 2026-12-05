package cognito

import (
	"strings"
)

// filterable are the attributes ListUsers can filter on.
var filterable = []string{"username", "email", "phone_number", "name", "given_name", "family_name",
	"preferred_username", "cognito:user_status", "status", "sub"}

// userFilter is a parsed ListUsers Filter: one attribute, `=` or `^=`
// (starts with), and a quoted value.
type userFilter struct {
	Attr   string
	Prefix bool
	Value  string
}

// parseFilter reads Cognito's filter syntax: `attribute = "value"` or
// `attribute ^= "value"`. An empty filter matches every user (nil).
func parseFilter(s string) (*userFilter, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	i := 0
	skip := func() {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
	}
	start := i
	for i < len(s) && s[i] != ' ' && s[i] != '=' && s[i] != '^' && s[i] != '\t' {
		i++
	}
	f := &userFilter{Attr: s[start:i]}
	if f.Attr == "" {
		return nil, filterError("expected an attribute name at the start of %q", s)
	}
	known := false
	for _, a := range filterable {
		known = known || a == f.Attr
	}
	if !known {
		return nil, filterError("can't filter on %q; use one of %s", f.Attr, strings.Join(filterable, ", "))
	}
	skip()
	switch {
	case strings.HasPrefix(s[i:], "^="):
		f.Prefix = true
		i += 2
	case strings.HasPrefix(s[i:], "="):
		i++
	default:
		return nil, filterError("expected = or ^= after %q", f.Attr)
	}
	skip()
	if i >= len(s) || s[i] != '"' {
		return nil, filterError("the value must be in double quotes")
	}
	i++
	var value strings.Builder
	closed := false
	for i < len(s) {
		c := s[i]
		i++
		if c == '\\' && i < len(s) {
			value.WriteByte(s[i])
			i++
			continue
		}
		if c == '"' {
			closed = true
			break
		}
		value.WriteByte(c)
	}
	if !closed {
		return nil, filterError("the value is missing its closing double quote")
	}
	skip()
	if i < len(s) {
		return nil, filterError("unexpected %q after the value; ListUsers filters one attribute", s[i:])
	}
	f.Value = value.String()
	return f, nil
}

func filterError(format string, args ...any) error {
	return invalidParam("Error while parsing filter: "+format, args...)
}

// Match reports whether a value passes the filter.
func (f *userFilter) Match(value string, present bool) bool {
	if f == nil {
		return true
	}
	if !present {
		return false
	}
	if f.Prefix {
		return strings.HasPrefix(value, f.Value)
	}
	return value == f.Value
}

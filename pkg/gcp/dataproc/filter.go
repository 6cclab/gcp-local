package dataproc

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

var conditionPattern = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9._-]*)\s*(<=|>=|!=|=|<|>)\s*(?:"([^"]*)"|([^\s"=<>!]+))(?:\s+|$)`)
var andPattern = regexp.MustCompile(`^(?i:AND)\s+`)

type condition struct{ field, operator, value string }
type filter []condition

func parseFilter(input string, fields ...string) (filter, error) {
	input = strings.TrimSpace(input)
	var out filter
	for input != "" {
		m := conditionPattern.FindStringSubmatch(input)
		if m == nil {
			return nil, invalid("Invalid filter near %q.", input)
		}
		field, op, value := m[1], m[2], m[3]+m[4]
		label := strings.HasPrefix(field, "labels.") && len(field) > len("labels.")
		if !label && !slices.Contains(fields, field) {
			return nil, invalid("Unknown filter field %q.", field)
		}
		if field == "insertTime" || field == "create_time" {
			if _, err := time.Parse(time.RFC3339, value); err != nil || m[4] != "" {
				return nil, invalid("insertTime requires a quoted RFC 3339 timestamp.")
			}
		} else if op != "=" {
			return nil, invalid("Filter field %q requires equality.", field)
		}
		out = append(out, condition{field, op, value})
		input = strings.TrimSpace(input[len(m[0]):])
		if and := andPattern.FindString(input); and != "" {
			input = strings.TrimSpace(input[len(and):])
		}
	}
	return out, nil
}

func (f filter) matches(labels, fields map[string]string) bool {
	for _, c := range f {
		value, ok := fields[c.field]
		if key, label := strings.CutPrefix(c.field, "labels."); label {
			value, ok = labels[key]
		}
		if !ok {
			return false
		}
		if c.value == "*" || value == c.value && c.operator == "=" {
			continue
		}
		if c.field == "status.state" {
			if c.value == "ACTIVE" && slices.Contains([]string{"CREATING", "STARTING", "RUNNING", "UPDATING"}, value) ||
				c.value == "INACTIVE" && slices.Contains([]string{"DELETING", "ERROR", "STOPPING", "STOPPED"}, value) {
				continue
			}
		}
		if c.field == "insertTime" || c.field == "create_time" {
			a, aerr := time.Parse(time.RFC3339Nano, value)
			b, berr := time.Parse(time.RFC3339Nano, c.value)
			if aerr != nil || berr != nil {
				return false
			}
			cmp := a.Compare(b)
			if c.operator == "=" && cmp == 0 || c.operator == "!=" && cmp != 0 ||
				c.operator == "<" && cmp < 0 || c.operator == "<=" && cmp <= 0 ||
				c.operator == ">" && cmp > 0 || c.operator == ">=" && cmp >= 0 {
				continue
			}
		}
		return false
	}
	return true
}

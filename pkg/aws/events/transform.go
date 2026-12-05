package events

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// JSONPath reads the part of the event a target's InputPath or an
// InputPathsMap entry names: $, $.a.b, $.a[0], $.a['b-c'].
func JSONPath(doc any, path string) (any, bool) {
	if !strings.HasPrefix(path, "$") {
		return nil, false
	}
	cur := doc
	rest := path[1:]
	for rest != "" {
		switch rest[0] {
		case '.':
			end := 1
			for end < len(rest) && rest[end] != '.' && rest[end] != '[' {
				end++
			}
			key := rest[1:end]
			m, ok := cur.(map[string]any)
			if !ok || key == "" {
				return nil, false
			}
			if cur, ok = m[key]; !ok {
				return nil, false
			}
			rest = rest[end:]
		case '[':
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				return nil, false
			}
			inner := rest[1:end]
			if q := strings.Trim(inner, `'"`); q != inner {
				m, ok := cur.(map[string]any)
				if !ok {
					return nil, false
				}
				if cur, ok = m[q]; !ok {
					return nil, false
				}
			} else {
				i, err := strconv.Atoi(inner)
				a, ok := cur.([]any)
				if err != nil || !ok || i < 0 || i >= len(a) {
					return nil, false
				}
				cur = a[i]
			}
			rest = rest[end+1:]
		default:
			return nil, false
		}
	}
	return cur, true
}

// ValidPath reports whether s is a path JSONPath can follow.
func ValidPath(s string) bool {
	if !strings.HasPrefix(s, "$") {
		return false
	}
	return pathSyntax.MatchString(s)
}

var pathSyntax = regexp.MustCompile(`^\$((\.[^.\[\]\s]+)|(\[\d+\])|(\[['"][^'"\]]*['"]\]))*$`)

var placeholder = regexp.MustCompile(`<([A-Za-z0-9_.\-]+)>`)

// Transform fills an InputTemplate. Each <name> is replaced by the value the
// InputPathsMap path (or a reserved name like aws.events.rule-name) gives. A
// string value goes in as text, any other value as its JSON. In a JSON
// template, a value outside quotes is written as JSON, so a string gets its
// quotes; inside quotes it is escaped to stay valid.
func Transform(paths map[string]string, template string, event any, reserved map[string]any) (string, error) {
	vars := map[string]any{}
	for name, path := range paths {
		v, ok := JSONPath(event, path)
		if !ok {
			vars[name] = nil
			continue
		}
		vars[name] = v
	}
	for name, v := range reserved {
		vars[name] = v
	}
	trimmed := strings.TrimSpace(template)
	jsonTemplate := (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]"))

	var out strings.Builder
	inString, escaped := false, false
	for i := 0; i < len(template); {
		c := template[i]
		if jsonTemplate {
			switch {
			case escaped:
				escaped = false
			case c == '\\' && inString:
				escaped = true
			case c == '"':
				inString = !inString
			}
		}
		if c == '<' {
			if loc := placeholder.FindStringSubmatchIndex(template[i:]); loc != nil && loc[0] == 0 {
				name := template[i+loc[2] : i+loc[3]]
				if v, known := vars[name]; known {
					s, err := render(v, jsonTemplate, inString)
					if err != nil {
						return "", err
					}
					out.WriteString(s)
					i += loc[1]
					continue
				}
			}
		}
		out.WriteByte(c)
		i++
	}
	return out.String(), nil
}

func render(v any, jsonTemplate, inString bool) (string, error) {
	switch t := v.(type) {
	case nil:
		if jsonTemplate && !inString {
			return "null", nil
		}
		return "", nil
	case string:
		if !jsonTemplate {
			return t, nil
		}
		b, err := json.Marshal(t)
		if err != nil {
			return "", fmt.Errorf("couldn't render a value: %w", err)
		}
		if inString {
			return string(b[1 : len(b)-1]), nil
		}
		return string(b), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("couldn't render a value: %w", err)
	}
	return string(b), nil
}

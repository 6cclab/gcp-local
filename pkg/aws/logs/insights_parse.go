package logs

import (
	"fmt"
	"regexp"
	"strings"
)

type extraction struct {
	field   string
	pattern *regexp.Regexp
	names   []string
}

func parseExtraction(s string) (extraction, error) {
	rule := extraction{field: "@message"}
	if s == "" {
		return rule, fmt.Errorf("expected a glob or a /regex/")
	}
	if !strings.ContainsRune("\"'/", rune(s[0])) {
		field, rest := cutWord(s)
		if !fieldName.MatchString(field) {
			return rule, fmt.Errorf("invalid source field %q", field)
		}
		rule.field = strings.Trim(field, "`")
		s = strings.TrimSpace(rest)
	}
	if s == "" || !strings.ContainsRune("\"'/", rune(s[0])) {
		return rule, fmt.Errorf("expected a glob or a /regex/")
	}
	end := closingQuote(s)
	if end < 0 {
		return rule, fmt.Errorf("pattern isn't closed with %c", s[0])
	}
	tail := strings.TrimSpace(s[end+1:])
	pattern := s[1:end]
	if s[0] == '/' {
		if tail != "" {
			return rule, fmt.Errorf("unexpected %q after regex", tail)
		}
	} else {
		as, fields := cutWord(tail)
		if !strings.EqualFold(as, "as") {
			return rule, fmt.Errorf("glob needs as followed by field names")
		}
		names, err := parseFieldList(fields)
		if err != nil {
			return rule, err
		}
		glob, err := unquoteString(s[:end+1])
		if err != nil {
			return rule, err
		}
		parts := strings.Split(glob, "*")
		if len(parts)-1 != len(names) {
			return rule, fmt.Errorf("glob needs one alias per wildcard")
		}
		rule.names = names
		var re strings.Builder
		re.WriteString("(?s)")
		for i, part := range parts {
			if i > 0 {
				if i == len(parts)-1 && part == "" {
					re.WriteString("(.*)")
				} else {
					re.WriteString("(.*?)")
				}
			}
			re.WriteString(regexp.QuoteMeta(part))
		}
		pattern = re.String()
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return rule, fmt.Errorf("invalid pattern: %w", err)
	}
	rule.pattern = re
	if s[0] == '/' {
		rule.names = re.SubexpNames()[1:]
		if len(addFields(nil, rule.names...)) == 0 {
			return rule, fmt.Errorf("regex needs a named capture group")
		}
	}
	return rule, nil
}

func closingQuote(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
		} else if s[i] == s[0] {
			return i
		}
	}
	return -1
}

func (rule extraction) apply(rows []queryRow) []queryRow {
	for i := range rows {
		source, ok := rows[i].get(rule.field)
		if !ok {
			continue
		}
		match := rule.pattern.FindStringSubmatchIndex(source)
		if match == nil {
			continue
		}
		for j, name := range rule.names {
			start, end := match[2*j+2], match[2*j+3]
			if name != "" && start >= 0 {
				rows[i].set(name, source[start:end])
			}
		}
	}
	return rows
}

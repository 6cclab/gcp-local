package compute

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

var templateVariable = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)
var rewriteVariable = regexp.MustCompile(`\{([a-zA-Z][a-zA-Z0-9_]*)\}`)

func pathTemplate(pattern string) (*regexp.Regexp, error) {
	invalid := fmt.Errorf("invalid path template %q", pattern)
	if !strings.HasPrefix(pattern, "/") || len(pattern) > 255 {
		return nil, invalid
	}
	var expression strings.Builder
	expression.WriteString("^/")
	names := map[string]bool{}
	operators := 0
	for rest := pattern[1:]; ; {
		part, next, more := strings.Cut(rest, "/")
		if strings.HasPrefix(rest, "{") {
			spec, tail, found := strings.Cut(rest[1:], "}")
			name, glob, explicit := strings.Cut(spec, "=")
			if !found || !templateVariable.MatchString(name) || names[name] || (tail != "" && !strings.HasPrefix(tail, "/")) {
				return nil, invalid
			}
			names[name] = true
			if !explicit {
				glob = "*"
			}
			operators++
			expression.WriteString("(?P<" + name + ">")
			for i, segment := range strings.Split(glob, "/") {
				if i > 0 {
					expression.WriteByte('/')
				}
				re, ok := templateSegment(segment)
				if !ok || segment == "" || segment == "**" && (!strings.HasSuffix(glob, "**") || tail != "") {
					return nil, invalid
				}
				expression.WriteString(re)
			}
			expression.WriteByte(')')
			next, more = strings.CutPrefix(tail, "/")
		} else {
			re, ok := templateSegment(part)
			if !ok || part == "**" && more {
				return nil, invalid
			}
			if part == "*" || part == "**" {
				operators++
			}
			expression.WriteString(re)
		}
		if !more {
			break
		}
		expression.WriteByte('/')
		rest = next
	}
	if operators > 5 {
		return nil, invalid
	}
	return regexp.Compile(expression.String() + "$")
}

func templateSegment(segment string) (string, bool) {
	switch segment {
	case "*":
		return "[^/]+", true
	case "**":
		return ".*", true
	}
	return regexp.QuoteMeta(segment), !strings.ContainsAny(segment, "{}*?#")
}

func templateCaptures(re *regexp.Regexp, path string) map[string]string {
	match := re.FindStringSubmatch(path)
	if match == nil {
		return nil
	}
	values := map[string]string{}
	for i, name := range re.SubexpNames() {
		if name != "" {
			values[name] = match[i]
		}
	}
	return values
}

func validateTemplateRewrite(re *regexp.Regexp, rewrite string) error {
	if rewrite == "" {
		return nil
	}
	if re != nil && strings.HasPrefix(rewrite, "/") && len(rewrite) <= 255 {
		valid := true
		for _, variable := range rewriteVariable.FindAllStringSubmatch(rewrite, -1) {
			valid = valid && re.SubexpIndex(variable[1]) > 0
		}
		if valid && len(re.SubexpNames()) > 1 && !strings.ContainsAny(rewriteVariable.ReplaceAllString(rewrite, ""), "{}*?#") {
			return nil
		}
	}
	return fmt.Errorf("invalid path template rewrite %q", rewrite)
}

var maskVariable = regexp.MustCompile(`<(service|function|tag)>`)

func maskedService(mask, host, path, variable string) string {
	if mask == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".localhost")
	original := strings.TrimPrefix(strings.TrimPrefix(mask, "https://"), "http://")
	input := host + path
	if strings.HasPrefix(original, "/") {
		input = path
	}
	var expr strings.Builder
	start := 0
	for _, span := range maskVariable.FindAllStringSubmatchIndex(original, -1) {
		expr.WriteString(regexp.QuoteMeta(original[start:span[0]]))
		expr.WriteString("(?P<" + original[span[2]:span[3]] + ">[a-zA-Z0-9-]+)")
		start = span[1]
	}
	expr.WriteString(regexp.QuoteMeta(original[start:]))
	re, err := regexp.Compile("^" + expr.String() + "(?:/.*)?$")
	if err != nil {
		return ""
	}
	return templateCaptures(re, input)[variable]
}

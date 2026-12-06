// Package eventpattern matches Eventarc path patterns.
package eventpattern

import (
	"regexp"
	"strings"
)

var capture = regexp.MustCompile(`^\{[A-Za-z0-9_]+(=([^{}=/]+))?\}$`)

// Valid reports whether a path has the Eventarc resource pattern syntax.
func Valid(pattern string) bool {
	multiple := false
	for _, segment := range strings.Split(strings.TrimPrefix(pattern, "/"), "/") {
		segment = expression(segment)
		switch {
		case segment == "**":
			if multiple {
				return false
			}
			multiple = true
		case segment == "" || strings.ContainsAny(segment, "{}") || strings.Count(segment, "*") > 1:
			return false
		}
	}
	return true
}

func expression(segment string) string {
	match := capture.FindStringSubmatch(segment)
	if match == nil {
		return segment
	}
	if match[2] == "" {
		return "*"
	}
	return match[2]
}

// Match reports whether a resource path matches an Eventarc pattern.
func Match(patternText, value string) bool {
	pattern, path := strings.Split(strings.TrimPrefix(patternText, "/"), "/"), strings.Split(strings.TrimPrefix(value, "/"), "/")
	// Match each pattern prefix against the possible lengths of the path.
	// This also bounds matching time when the pattern has several ** parts.
	previous := make([]bool, len(path)+1)
	previous[0] = true
	for _, segment := range pattern {
		current := make([]bool, len(path)+1)
		segment = expression(segment)
		multiple := segment == "**"
		prefix, suffix, glob := strings.Cut(segment, "*")
		current[0] = multiple && previous[0]
		for i, part := range path {
			if multiple {
				current[i+1] = previous[i+1] || current[i]
			} else {
				current[i+1] = previous[i] && (segment == part || glob && part != "" && len(part) >= len(prefix)+len(suffix) && strings.HasPrefix(part, prefix) && strings.HasSuffix(part, suffix))
			}
		}
		previous = current
	}
	return previous[len(path)]
}

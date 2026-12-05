package apigateway

import (
	"encoding/json"
	"strings"
)

// policyVerdict is what an authorizer's policy says about one method.
type policyVerdict int

const (
	verdictImplicitDeny policyVerdict = iota
	verdictAllow
	verdictExplicitDeny
)

// evaluatePolicy checks an authorizer's IAM policy document for
// execute-api:Invoke on methodArn: an explicit Deny wins, then a matching
// Allow, and anything else is denied. Actions and resources may use * and ?.
func evaluatePolicy(policy any, methodArn string) policyVerdict {
	if s, ok := policy.(string); ok {
		var parsed any
		if json.Unmarshal([]byte(s), &parsed) != nil {
			return verdictImplicitDeny
		}
		policy = parsed
	}
	p, _ := policy.(map[string]any)
	var statements []any
	switch s := p["Statement"].(type) {
	case []any:
		statements = s
	case map[string]any:
		statements = []any{s}
	}
	verdict := verdictImplicitDeny
	for _, raw := range statements {
		st, _ := raw.(map[string]any)
		if !anyMatch(st["Action"], "execute-api:Invoke", true) {
			continue
		}
		if !anyMatch(st["Resource"], methodArn, false) {
			continue
		}
		switch st["Effect"] {
		case "Deny":
			return verdictExplicitDeny
		case "Allow":
			verdict = verdictAllow
		}
	}
	return verdict
}

// anyMatch reports whether value (a string or a list) has a pattern that
// matches s. IAM compares action names without case.
func anyMatch(value any, s string, fold bool) bool {
	var patterns []string
	switch v := value.(type) {
	case string:
		patterns = []string{v}
	case []any:
		for _, x := range v {
			if p, ok := x.(string); ok {
				patterns = append(patterns, p)
			}
		}
	}
	for _, p := range patterns {
		if fold {
			p, s = strings.ToLower(p), strings.ToLower(s)
		}
		if wildcard(p, s) {
			return true
		}
	}
	return false
}

// wildcard matches s against a pattern where * is any run and ? one character.
func wildcard(pattern, s string) bool {
	p, t := []rune(pattern), []rune(s)
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi++
			ti++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ti
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

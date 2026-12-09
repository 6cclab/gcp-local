package iam

// Pure rules of workload identity federation: attribute mappings, attribute
// conditions and the principal names a mapped identity has. No I/O, so they
// are unit-tested on their own.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
)

const (
	maxMappedAttributes = 50
	maxSubjectBytes     = 127
	maxAttributeBytes   = 127
	maxConditionBytes   = 4096
)

var attributeKey = regexp.MustCompile(`^attribute\.[A-Za-z0-9_-]{1,100}$`)

// Mapped is an external identity after the provider's attribute mapping.
type Mapped struct {
	Subject    string
	Groups     []string
	Attributes map[string]string
}

// defaultMapping is what a provider with no attribute mapping uses.
func defaultMapping(oidc bool) map[string]string {
	if oidc {
		return map[string]string{"google.subject": "assertion.sub"}
	}
	return map[string]string{"google.subject": "assertion.arn"}
}

// validateMapping checks the keys of an attribute mapping and that every
// expression compiles.
func validateMapping(mapping map[string]string) error {
	custom := 0
	for key, expr := range mapping {
		switch {
		case key == "google.subject" || key == "google.groups":
		case attributeKey.MatchString(key):
			custom++
		default:
			return fmt.Errorf("invalid attribute mapping key %q: use google.subject, google.groups or attribute.NAME", key)
		}
		if err := iamcondition.ValidateAssertion(expr); err != nil {
			return fmt.Errorf("invalid expression for %s: %v", key, firstLine(err.Error()))
		}
	}
	if custom > maxMappedAttributes {
		return fmt.Errorf("a provider maps at most %d custom attributes, got %d", maxMappedAttributes, custom)
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// validateCondition checks an attribute condition compiles.
func validateCondition(expr string) error {
	if len(expr) > maxConditionBytes {
		return fmt.Errorf("the attribute condition is %d bytes: the limit is %d", len(expr), maxConditionBytes)
	}
	if err := iamcondition.ValidateAssertion(expr); err != nil {
		return fmt.Errorf("invalid attribute condition: %v", firstLine(err.Error()))
	}
	return nil
}

// MapAttributes applies a provider's attribute mapping to the claims of an
// external token. google.subject has to produce a value; an attribute whose
// expression fails (the claim isn't in the token) is left out.
func MapAttributes(mapping map[string]string, assertion map[string]any) (Mapped, error) {
	m := Mapped{Attributes: map[string]string{}}
	eval := func(expr string) (any, error) {
		google := map[string]any{"subject": m.Subject, "groups": m.Groups}
		return iamcondition.EvalAssertion(expr, assertion, google, m.Attributes)
	}
	expr, ok := mapping["google.subject"]
	if !ok {
		return m, fmt.Errorf("the provider's attribute mapping has no google.subject")
	}
	v, err := eval(expr)
	subject, isString := v.(string)
	if err != nil || !isString || subject == "" {
		reason := "it produced no value"
		if err != nil {
			reason = firstLine(err.Error())
		}
		return m, fmt.Errorf("google.subject (%s) couldn't be mapped from the token: %s", expr, reason)
	}
	if len(subject) > maxSubjectBytes {
		return m, fmt.Errorf("google.subject is %d bytes: the limit is %d", len(subject), maxSubjectBytes)
	}
	m.Subject = subject
	if expr, ok := mapping["google.groups"]; ok {
		switch g := mustEval(eval, expr).(type) {
		case []string:
			m.Groups = g
		case string:
			if g != "" {
				m.Groups = []string{g}
			}
		}
	}
	keys := make([]string, 0, len(mapping))
	for k := range mapping {
		if strings.HasPrefix(k, "attribute.") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		s, ok := mustEval(eval, mapping[k]).(string)
		if !ok || s == "" {
			continue
		}
		if len(s) > maxAttributeBytes {
			return m, fmt.Errorf("%s is %d bytes: the limit is %d", k, len(s), maxAttributeBytes)
		}
		m.Attributes[strings.TrimPrefix(k, "attribute.")] = s
	}
	return m, nil
}

func mustEval(eval func(string) (any, error), expr string) any {
	v, _ := eval(expr)
	return v
}

// CheckCondition evaluates a provider's attribute condition. An empty
// condition allows every token. A condition that can't be evaluated (it
// reads a claim the token doesn't have) refuses the token.
func CheckCondition(expr string, assertion map[string]any, m Mapped) bool {
	if expr == "" {
		return true
	}
	attrs := m.Attributes
	if attrs == nil {
		attrs = map[string]string{}
	}
	google := map[string]any{"subject": m.Subject, "groups": m.Groups}
	v, err := iamcondition.EvalAssertion(expr, assertion, google, attrs)
	ok, isBool := v.(bool)
	return err == nil && isBool && ok
}

// principalBase is how IAM policies name a pool's identities.
func principalBase(projectNumber, pool string) string {
	return "iam.googleapis.com/projects/" + projectNumber + "/locations/global/workloadIdentityPools/" + pool
}

// PrincipalNames returns the policy members a mapped identity is: its own
// principal:// name, and the principalSet:// names of the pool, of each of
// its groups and of each of its attributes.
func PrincipalNames(projectNumber, pool string, m Mapped) (member string, sets []string) {
	base := principalBase(projectNumber, pool)
	member = "principal://" + base + "/subject/" + m.Subject
	sets = append(sets, "principalSet://"+base+"/*")
	for _, g := range m.Groups {
		sets = append(sets, "principalSet://"+base+"/group/"+g)
	}
	names := make([]string, 0, len(m.Attributes))
	for k := range m.Attributes {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		sets = append(sets, "principalSet://"+base+"/attribute."+k+"/"+m.Attributes[k])
	}
	return member, sets
}

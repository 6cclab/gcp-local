package cloudformation

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A stack policy says which resources a stack update may change. With no
// policy every update is allowed; with one, an update is denied unless a
// statement allows it and none denies it.

type stackPolicy struct {
	Statement []policyStatement
}

type policyStatement struct {
	Effect      string
	Action      stringList
	Principal   any
	Resource    stringList
	NotResource stringList
	Condition   map[string]map[string]stringList
}

// stringList reads a JSON string or list of strings.
type stringList []string

func (l *stringList) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*l = stringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return fmt.Errorf("values must be strings")
	}
	*l = many
	return nil
}

var stackPolicyActions = []string{"Update:Modify", "Update:Replace", "Update:Delete", "Update:*"}

func parseStackPolicy(body string) (*stackPolicy, error) {
	if strings.TrimSpace(body) == "" {
		return nil, nil
	}
	var p stackPolicy
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		return nil, fmt.Errorf("Invalid stack policy: %v", err)
	}
	if len(p.Statement) == 0 {
		return nil, fmt.Errorf("Invalid stack policy: Statement is required")
	}
	for i, s := range p.Statement {
		at := fmt.Sprintf("Statement [#%d]", i+1)
		if s.Effect != "Allow" && s.Effect != "Deny" {
			return nil, fmt.Errorf("Invalid stack policy: %s needs an Effect of Allow or Deny", at)
		}
		if len(s.Action) == 0 {
			return nil, fmt.Errorf("Invalid stack policy: %s needs an Action", at)
		}
		for _, action := range s.Action {
			if !slices.Contains(stackPolicyActions, action) {
				return nil, fmt.Errorf("Invalid stack policy: %s has the unknown Action %s", at, action)
			}
		}
		if principal, ok := s.Principal.(string); !ok || principal != "*" {
			return nil, fmt.Errorf("Invalid stack policy: %s needs a Principal of \"*\"", at)
		}
		if len(s.Resource) == 0 && len(s.NotResource) == 0 {
			return nil, fmt.Errorf("Invalid stack policy: %s needs a Resource or a NotResource", at)
		}
		for operator, keys := range s.Condition {
			if operator != "StringEquals" && operator != "StringLike" {
				return nil, fmt.Errorf("Invalid stack policy: %s has the unsupported condition operator %s", at, operator)
			}
			for key := range keys {
				if key != "ResourceType" {
					return nil, fmt.Errorf("Invalid stack policy: %s has the unsupported condition key %s", at, key)
				}
			}
		}
	}
	return &p, nil
}

// policyPatternMatches matches a policy pattern where * is any run of
// characters and ? is any one character.
func policyPatternMatches(pattern, value string) bool {
	expression := regexp.QuoteMeta(pattern)
	expression = strings.ReplaceAll(expression, `\*`, ".*")
	expression = strings.ReplaceAll(expression, `\?`, ".")
	ok, _ := regexp.MatchString("^"+expression+"$", value)
	return ok
}

func (s policyStatement) matches(action, logicalID, kind string) bool {
	if !slices.Contains(s.Action, "Update:*") && !slices.Contains(s.Action, action) {
		return false
	}
	resource := "LogicalResourceId/" + logicalID
	listed := slices.ContainsFunc(s.Resource, func(pattern string) bool { return policyPatternMatches(pattern, resource) })
	switch {
	case len(s.Resource) > 0 && !listed:
		return false
	case len(s.NotResource) > 0 && slices.ContainsFunc(s.NotResource, func(pattern string) bool { return policyPatternMatches(pattern, resource) }):
		return false
	}
	for operator, keys := range s.Condition {
		for _, patterns := range keys {
			matched := slices.ContainsFunc(patterns, func(pattern string) bool {
				if operator == "StringLike" {
					return policyPatternMatches(pattern, kind)
				}
				return pattern == kind
			})
			if !matched {
				return false
			}
		}
	}
	return true
}

// check returns the error AWS gives when the policy doesn't allow the action
// on the resource. A nil policy allows everything.
func (p *stackPolicy) check(action, logicalID, kind string) error {
	if p == nil {
		return nil
	}
	allowed := false
	for i, s := range p.Statement {
		if !s.matches(action, logicalID, kind) {
			continue
		}
		if s.Effect == "Deny" {
			return fmt.Errorf("Action denied by stack policy: Statement [#%d] does not allow [%s] for resource [%s].", i+1, action, logicalID)
		}
		allowed = true
	}
	if !allowed {
		return fmt.Errorf("Action denied by stack policy: Statement [#0] does not allow [%s] for resource [%s].", action, logicalID)
	}
	return nil
}

// policyBody reads a stack policy given inline or by URL and validates it.
func (s *Service) policyBody(ctx context.Context, body, url string) (string, error) {
	if body != "" && url != "" {
		return "", invalid("Specify either StackPolicyBody or StackPolicyURL, not both")
	}
	if url != "" {
		var err error
		if body, err = s.templateBody(ctx, "", url); err != nil {
			return "", err
		}
	}
	if _, err := parseStackPolicy(body); err != nil {
		return "", invalid("Error validating stack policy: %s", err)
	}
	return body, nil
}

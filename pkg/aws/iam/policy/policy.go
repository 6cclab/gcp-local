// Package policy evaluates IAM policy documents independently of service state.
package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type Values []string

func (v *Values) UnmarshalJSON(data []byte) error {
	var list []any
	if len(data) == 0 {
		return fmt.Errorf("missing policy value")
	}
	if data[0] != '[' {
		data = append(append([]byte{'['}, data...), ']')
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&list); err != nil {
		return err
	}
	*v = make(Values, 0, len(list))
	for _, item := range list {
		switch val := item.(type) {
		case string:
			*v = append(*v, val)
		case json.Number, bool:
			*v = append(*v, fmt.Sprint(val))
		default:
			return fmt.Errorf("invalid policy value %v", item)
		}
	}
	return nil
}

type principals map[string]Values

func (p *principals) UnmarshalJSON(data []byte) error {
	if string(data) == `"*"` {
		*p = principals{"*": {"*"}}
		return nil
	}
	return json.Unmarshal(data, (*map[string]Values)(p))
}

type Position struct{ Line, Column int }

type Statement struct {
	StartPosition, EndPosition               Position `json:"-"`
	Sid, Effect                              string
	Action, NotAction, Resource, NotResource Values
	Principal, NotPrincipal                  principals
	Condition                                map[string]map[string]Values
}
type Document []Statement

func Parse(raw string) (Document, error) {
	var wrapper struct{ Statement json.RawMessage }
	if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
		return nil, err
	}
	if len(wrapper.Statement) == 0 {
		return nil, fmt.Errorf("policy has no Statement")
	}
	var entries []json.RawMessage
	switch wrapper.Statement[0] {
	case '{':
		entries = []json.RawMessage{wrapper.Statement}
	case '[':
		if err := json.Unmarshal(wrapper.Statement, &entries); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("Statement must be an object or an array")
	}
	doc := make(Document, 0, len(entries))
	body := []byte(raw)
	start := max(0, bytes.Index(body, wrapper.Statement))
	for _, entry := range entries {
		var statement Statement
		if err := json.Unmarshal(entry, &statement); err != nil {
			return nil, err
		}
		pos := bytes.Index(body[start:], entry)
		if pos >= 0 {
			start += pos
			statement.StartPosition = documentPosition(body, start)
			start += len(entry)
			statement.EndPosition = documentPosition(body, start)
		}
		doc = append(doc, statement)
	}
	return doc, nil
}

func documentPosition(body []byte, offset int) Position {
	before := body[:offset]
	return Position{Line: bytes.Count(before, []byte{'\n'}) + 1, Column: offset - bytes.LastIndexByte(before, '\n')}
}

type Request struct {
	Action, Resource                                                 string
	Principal, PrincipalARN, Account, PrincipalType, ResourceAccount string
	Context                                                          map[string][]string
	Root, RequireResource                                            bool
}

type Result struct {
	Allowed, Explicit bool
	Policy            string
}

const (
	Identity = "identity-based policy"
	Resource = "resource-based policy"
	Boundary = "permissions boundary"
	Session  = "session policy"
	SCP      = "service control policy"
	RCP      = "resource control policy"
)

func (r Result) Reason(action string) string {
	if r.Explicit {
		return "with an explicit deny in a " + r.Policy
	}
	return "because no " + r.Policy + " allows the " + action + " action"
}

type Policies struct {
	Identity, Resource []Document
	// Nil means no limit. A present empty slice allows nothing.
	Boundary, Session []Document
	// Each inner slice holds the policies attached at one level of the hierarchy.
	SCP, RCP          [][]Document
	ManagementAccount string
}

func Evaluate(req Request, policies Policies) Result {
	context := make(map[string][]string, len(req.Context))
	for key, values := range req.Context {
		context[strings.ToLower(key)] = values
	}
	req.Context = context
	groups := []struct {
		name string
		docs []Document
	}{
		{Identity, policies.Identity}, {Resource, policies.Resource},
		{Boundary, policies.Boundary}, {Session, policies.Session},
	}
	allows := map[string]bool{}
	for _, group := range groups {
		for _, doc := range group.docs {
			for _, statement := range doc {
				if !statement.matches(req, group.name == Resource) {
					continue
				}
				if statement.Effect == "Deny" && (!req.Root || group.name == Resource) {
					return Result{Explicit: true, Policy: group.name}
				}
				if statement.Effect == "Allow" {
					allows[group.name] = true
				}
			}
		}
	}
	if result := organizationLimits(req, policies); !result.Allowed {
		return result
	}
	sameAccount := req.ResourceAccount == "" || req.Account == req.ResourceAccount
	service := req.PrincipalType == "Service" || req.PrincipalType == "Federated" || req.PrincipalType == "Anonymous"
	if service || sameAccount && allows[Resource] {
		return Result{Allowed: allows[Resource], Policy: Resource}
	}
	if !req.Root && !allows[Identity] {
		return Result{Policy: Identity}
	}
	if !req.Root && policies.Boundary != nil && !allows[Boundary] {
		return Result{Policy: Boundary}
	}
	if !req.Root && policies.Session != nil && !allows[Session] {
		return Result{Policy: Session}
	}
	if (!sameAccount || req.RequireResource) && !allows[Resource] {
		return Result{Policy: Resource}
	}
	return Result{Allowed: true}
}

func organizationLimits(req Request, policies Policies) Result {
	serviceLinked := isServiceLinkedRole(req.PrincipalARN, req.Account)
	service := req.PrincipalType == "Service" || req.PrincipalType == "Anonymous" || req.PrincipalType == "Federated"
	actionService, _, _ := strings.Cut(req.Action, ":")
	rcpSupported := slices.Contains([]string{"s3", "sts", "kms", "sqs", "secretsmanager"}, strings.ToLower(actionService))
	serviceLinkedTrust := req.PrincipalType == "Service" && strings.EqualFold(req.Action, "sts:AssumeRole") &&
		isServiceLinkedRole(req.Resource, req.ResourceAccount)
	groups := []struct {
		name   string
		levels [][]Document
		exempt bool
	}{
		{SCP, policies.SCP, serviceLinked || service || req.Account == "" || req.Account == policies.ManagementAccount},
		{RCP, policies.RCP, serviceLinked || serviceLinkedTrust || strings.EqualFold(req.Action, "kms:RetireGrant") || !rcpSupported || req.ResourceAccount == "" || req.ResourceAccount == policies.ManagementAccount},
	}
	var implicit string
	for _, group := range groups {
		if group.exempt || group.levels == nil {
			continue
		}
		if len(group.levels) == 0 && implicit == "" {
			implicit = group.name
		}
		for _, level := range group.levels {
			allowed := false
			for _, document := range level {
				for _, stmt := range document {
					if !stmt.matches(req, group.name == RCP) {
						continue
					}
					switch stmt.Effect {
					case "Deny":
						return Result{Explicit: true, Policy: group.name}
					case "Allow":
						allowed = true
					}
				}
			}
			if !allowed && implicit == "" {
				implicit = group.name
			}
		}
	}
	return Result{Allowed: implicit == "", Policy: implicit}
}

func isServiceLinkedRole(arn, account string) bool {
	return strings.HasPrefix(arn, "arn:aws:iam::"+account+":role/aws-service-role/")
}

func (s Statement) matches(r Request, resourcePolicy bool) bool {
	if !matchList(s.Action, s.NotAction, strings.ToLower(r.Action), func(pattern, value string) bool {
		return wildcard(strings.ToLower(pattern), value)
	}) {
		return false
	}
	if len(s.Resource)+len(s.NotResource) > 0 || !resourcePolicy {
		expandList := func(patterns Values) (Values, bool) {
			resolved := make(Values, 0, len(patterns))
			for _, pattern := range patterns {
				text, valid := expand(pattern, r.Context)
				if !valid {
					return nil, false
				}
				resolved = append(resolved, text)
			}
			return resolved, true
		}
		positive, posOK := expandList(s.Resource)
		negative, negOK := expandList(s.NotResource)
		if !posOK || !negOK || !matchList(positive, negative, r.Resource, wildcard) {
			return false
		}
	}
	if resourcePolicy {
		switch {
		case s.Principal != nil:
			if !s.Principal.matches(r) {
				return false
			}
		case s.NotPrincipal != nil:
			if s.NotPrincipal.matches(r) {
				return false
			}
		default:
			return false
		}
	}
	for operator, keys := range s.Condition {
		for key, expected := range keys {
			if !condition(operator, r.Context[strings.ToLower(key)], expected, r.Context) {
				return false
			}
		}
	}
	return true
}

func matchList(positive, negative Values, value string, match func(string, string) bool) bool {
	for _, pattern := range positive {
		if match(pattern, value) {
			return true
		}
	}
	if len(negative) == 0 || len(positive) != 0 {
		return false
	}
	for _, pattern := range negative {
		if match(pattern, value) {
			return false
		}
	}
	return true
}

func (p principals) matches(r Request) bool {
	for kind, values := range p {
		for _, value := range values {
			switch kind {
			case "*":
				if value == "*" {
					return true
				}
			case "AWS":
				if value == "*" {
					return true
				}
				if r.Account == "" {
					continue
				}
				if value == r.Principal || value == r.PrincipalARN ||
					value == r.Account || value == "arn:aws:iam::"+r.Account+":root" {
					return true
				}
			case "Service", "Federated":
				if r.PrincipalType == kind && value == r.Principal {
					return true
				}
			}
		}
	}
	return false
}

// wildcard matches IAM's two wildcard characters without interpreting regex syntax.
func wildcard(pattern, value string) bool {
	p, v := []rune(pattern), []rune(value)
	i, j, star, retry := 0, 0, -1, 0
	for j < len(v) {
		switch {
		case i < len(p) && (p[i] == '?' || p[i] == v[j] && p[i] != '*'):
			i++
			j++
		case i < len(p) && p[i] == '*':
			star, retry = i, j
			i++
		case star >= 0:
			retry++
			i, j = star+1, retry
		default:
			return false
		}
	}
	for i < len(p) && p[i] == '*' {
		i++
	}
	return i == len(p)
}

var variable = regexp.MustCompile(`\$\{([^}]+)\}`)

func expand(pattern string, context map[string][]string) (string, bool) {
	valid := true
	result := variable.ReplaceAllStringFunc(pattern, func(token string) string {
		name := strings.ToLower(token[2 : len(token)-1])
		switch name {
		case "*", "?", "$":
			return name
		}
		name, fallback, hasDefault := strings.Cut(name, ",")
		values := context[strings.ToLower(strings.TrimSpace(name))]
		if len(values) == 1 {
			return values[0]
		}
		if hasDefault {
			return strings.Trim(strings.TrimSpace(fallback), "'")
		}
		valid = false
		return ""
	})
	return result, valid
}

// KeyPolicy splits account delegation from the grants made to named principals.
func (d Document) KeyPolicy(account string) (grants, delegated Document) {
	for _, statement := range d {
		if statement.Effect != "Allow" {
			grants = append(grants, statement)
			continue
		}
		principal := principals{}
		for kind, values := range statement.Principal {
			for _, value := range values {
				if kind == "AWS" && (value == account || value == "arn:aws:iam::"+account+":root") {
					entry := statement
					entry.Principal = principals{"AWS": {value}}
					delegated = append(delegated, entry)
				} else {
					principal[kind] = append(principal[kind], value)
				}
			}
		}
		statement.Principal = principal
		grants = append(grants, statement)
	}
	return grants, delegated
}

// MissingContext reports condition keys absent from a simulation request.
func MissingContext(req Request, policies Policies) []string {
	present := map[string]bool{}
	for key, values := range req.Context {
		present[strings.ToLower(key)] = len(values) != 0
	}
	missing := map[string]string{}
	for i, group := range [][]Document{policies.Identity, policies.Resource, policies.Boundary, policies.Session} {
		for _, doc := range group {
			for _, statement := range doc {
				conditions := statement.Condition
				statement.Condition = nil
				if !statement.matches(req, i == 1) {
					continue
				}
				for op, keys := range conditions {
					if op == "Null" || strings.HasSuffix(op, "IfExists") {
						continue
					}
					for key := range keys {
						if lower := strings.ToLower(key); !present[lower] {
							missing[lower] = key
						}
					}
				}
			}
		}
	}
	result := []string{}
	for _, key := range missing {
		result = append(result, key)
	}
	slices.Sort(result)
	return result
}

// MatchingStatements reports the statements with a given effect that match req.
func (d Document) MatchingStatements(req Request, effect string, resourcePolicy bool) []Statement {
	keys := make(map[string][]string, len(req.Context))
	for k, v := range req.Context {
		keys[strings.ToLower(k)] = v
	}
	req.Context = keys
	var matches []Statement
	for _, statement := range d {
		if statement.Effect == effect && statement.matches(req, resourcePolicy) {
			matches = append(matches, statement)
		}
	}
	return matches
}

package iam

import (
	"context"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type simulationInput struct {
	PolicySourceArn                    string
	PolicyInputList                    []string
	PermissionsBoundaryPolicyInputList []string
	ActionNames                        []string
	ResourceArns                       []string
	ResourcePolicy                     string
	ResourceOwner                      string
	CallerArn                          string
	ContextEntries                     []struct {
		ContextKeyName   string
		ContextKeyValues []string
		ContextKeyType   string
	}
	pageIn
}

type boundaryDecision struct {
	AllowedByPermissionsBoundary bool
}

type matchedStatement struct {
	SourcePolicyId             string
	SourcePolicyType           string
	StartPosition, EndPosition policy.Position
}

type simulationResult struct {
	MatchedStatements                 []matchedStatement
	EvalActionName                    string
	EvalResourceName                  string
	EvalDecision                      string
	MissingContextValues              []string
	EvalDecisionDetails               map[string]string
	PermissionsBoundaryDecisionDetail *boundaryDecision
	ResourceSpecificResults           []resourceSimulation
}

type resourceSimulation struct {
	MatchedStatements                 []matchedStatement
	EvalResourceName                  string
	EvalResourceDecision              string
	MissingContextValues              []string
	EvalDecisionDetails               map[string]string
	PermissionsBoundaryDecisionDetail *boundaryDecision
}

type simulationOutput struct {
	EvaluationResults []simulationResult
	pageOut
}

func (s *Service) registerSimulation() {
	protocol.Register(s.table, "SimulateCustomPolicy", func(ctx context.Context, in *simulationInput) (*simulationOutput, error) {
		if len(in.PolicyInputList) == 0 {
			return nil, protocol.Invalid("PolicyInputList is required.")
		}
		return s.simulate(ctx, in, false)
	})
	protocol.Register(s.table, "SimulatePrincipalPolicy", func(ctx context.Context, in *simulationInput) (*simulationOutput, error) {
		if in.PolicySourceArn == "" {
			return nil, protocol.Invalid("PolicySourceArn is required.")
		}
		return s.simulate(ctx, in, true)
	})
}

func (s *Service) simulate(ctx context.Context, in *simulationInput, usePrincipal bool) (*simulationOutput, error) {
	if len(in.ActionNames) == 0 {
		return nil, protocol.Invalid("ActionNames is required.")
	}
	caller := protocol.CallerFrom(ctx)
	principal := PrincipalPolicies{ARN: in.CallerArn}
	var err error
	if usePrincipal {
		arn, err := awslocal.ParseARN(in.PolicySourceArn)
		if err != nil || arn.Service != "iam" || arn.Account != caller.Account {
			return nil, protocol.Invalid("PolicySourceArn must identify an IAM principal in your account.")
		}
		if name, ok := strings.CutPrefix(arn.Resource, "group/"); ok {
			db, err := s.dbs.For(arn.Account)
			if err != nil {
				return nil, err
			}
			var group groupRec
			if err := getIn(ctx, db, kindGroup, name[strings.LastIndex(name, "/")+1:], &group); err != nil {
				return nil, err
			}
			for _, raw := range group.Inline {
				doc, err := policy.Parse(raw)
				if err != nil {
					return nil, err
				}
				principal.Policies.Identity = append(principal.Policies.Identity, doc)
			}
			for _, ref := range group.Attached {
				doc, err := managedDocument(ctx, db, ref)
				if err != nil {
					return nil, err
				}
				principal.Policies.Identity = append(principal.Policies.Identity, doc)
			}
		} else {
			principal, err = s.PrincipalPolicies(ctx, in.PolicySourceArn)
			if err != nil {
				return nil, err
			}
		}
	}
	parse := func(documents []string) ([]policy.Document, error) {
		if len(documents) == 0 {
			return nil, nil
		}
		parsed := make([]policy.Document, 0, len(documents))
		for _, text := range documents {
			doc, err := policy.Parse(text)
			if err != nil {
				return nil, protocol.Errorf(400, "InvalidInput", "Invalid policy document: %v", err)
			}
			parsed = append(parsed, doc)
		}
		return parsed, nil
	}
	policies := principal.Policies
	additions, err := parse(in.PolicyInputList)
	if err != nil {
		return nil, err
	}
	policies.Identity = append(policies.Identity, additions...)
	if len(in.PermissionsBoundaryPolicyInputList) > 0 {
		policies.Boundary, err = parse(in.PermissionsBoundaryPolicyInputList)
		if err != nil {
			return nil, err
		}
	}
	if in.ResourcePolicy != "" {
		policies.Resource, err = parse([]string{in.ResourcePolicy})
		if err != nil {
			return nil, err
		}
	}
	resources := in.ResourceArns
	if len(resources) == 0 {
		resources = []string{"*"}
	}
	keys := map[string][]string{}
	for _, entry := range in.ContextEntries {
		keys[entry.ContextKeyName] = entry.ContextKeyValues
	}
	principalARN := in.CallerArn
	if principalARN == "" {
		principalARN = principal.ARN
	}
	account := caller.Account
	if arn, err := awslocal.ParseARN(principalARN); err == nil {
		account = arn.Account
	}
	var results []simulationResult
	for _, action := range in.ActionNames {
		for _, resource := range resources {
			owner := in.ResourceOwner
			if arn, err := awslocal.ParseARN(owner); err == nil {
				owner = arn.Account
			}
			if owner == "" {
				if arn, err := awslocal.ParseARN(resource); err == nil {
					owner = arn.Account
				}
			}
			request := policy.Request{Action: action, Resource: resource, Principal: principalARN, PrincipalARN: principalARN,
				PrincipalType: principal.Type, Account: account, ResourceAccount: owner, Context: keys}
			result := policy.Evaluate(request, policies)
			entry := simulationResult{EvalActionName: action, EvalResourceName: resource, EvalDecision: decision(result),
				MissingContextValues: policy.MissingContext(request, policies)}
			entry.MatchedStatements = simulationMatches(request, result, policies, len(principal.Policies.Identity), strings.ToLower(principal.Type))
			if policies.Boundary != nil {
				allowed := policy.Evaluate(request, policy.Policies{Identity: policies.Boundary}).Allowed
				entry.PermissionsBoundaryDecisionDetail = &boundaryDecision{AllowedByPermissionsBoundary: allowed}
			}
			if len(in.ResourceArns) > 0 {
				entry.ResourceSpecificResults = []resourceSimulation{{EvalResourceName: resource, EvalResourceDecision: entry.EvalDecision, MatchedStatements: entry.MatchedStatements,
					MissingContextValues: entry.MissingContextValues, PermissionsBoundaryDecisionDetail: entry.PermissionsBoundaryDecisionDetail}}
			}
			results = append(results, entry)
		}
	}
	items, paging, err := page(results, in.pageIn)
	return &simulationOutput{EvaluationResults: items, pageOut: paging}, err
}

func decision(result policy.Result) string {
	switch {
	case result.Allowed:
		return "allowed"
	case result.Explicit:
		return "explicitDeny"
	default:
		return "implicitDeny"
	}
}

func simulationMatches(req policy.Request, result policy.Result, policies policy.Policies, attached int, principalType string) []matchedStatement {
	effect := ""
	switch {
	case result.Allowed:
		effect = "Allow"
	case result.Explicit:
		effect = "Deny"
	default:
		return nil
	}
	var matches []matchedStatement
	groups := []struct {
		docs              []policy.Document
		sourceType, label string
		resource          bool
	}{
		{policies.Identity[:attached], principalType, "PolicySource", false},
		{policies.Identity[attached:], "none", "PolicyInputList", false},
		{policies.Resource, "resource", "ResourcePolicy", true},
		{policies.Boundary, "user-managed", "PermissionsBoundaryPolicyInputList", false},
	}
	for _, group := range groups {
		for i, document := range group.docs {
			for _, statement := range document.MatchingStatements(req, effect, group.resource) {
				matches = append(matches, matchedStatement{
					SourcePolicyId: group.label + "." + strconv.Itoa(i+1), SourcePolicyType: group.sourceType,
					StartPosition: statement.StartPosition, EndPosition: statement.EndPosition,
				})
			}
		}
	}
	return matches
}

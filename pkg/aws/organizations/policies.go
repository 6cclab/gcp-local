package organizations

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"reflect"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
)

const (
	scp       = "SERVICE_CONTROL_POLICY"
	rcp       = "RESOURCE_CONTROL_POLICY"
	tagPolicy = "TAG_POLICY"
)

var defaults = map[string]string{scp: "p-FullAWSAccess", rcp: "p-RCPFullAWSAccess"}

type policyType struct{ Type, Status string }

type policySummary struct {
	entity
	Description, Type string
	AwsManaged        bool
}

type orgPolicy struct {
	PolicySummary policySummary
	Content       string
}

func (st *state) installDefaults() {
	for kind, id := range defaults {
		name := strings.TrimPrefix(id, "p-")
		content := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
		if kind == rcp {
			content = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`
		}
		st.Policies[id] = &orgPolicy{policySummary{entity{id, "arn:aws:organizations::aws:policy/" + strings.ToLower(kind) + "/" + id, name},
			"Allows access to every operation", kind, true}, content}
	}
}

func supportedPolicy(kind string) bool {
	switch kind {
	case scp, rcp, tagPolicy, "BACKUP_POLICY", "AISERVICES_OPT_OUT_POLICY":
		return true
	}
	return false
}

func validateContent(kind, content string) error {
	var obj map[string]json.RawMessage
	err := json.Unmarshal([]byte(content), &obj)
	if err == nil && (kind == scp || kind == rcp) {
		_, err = policy.Parse(content)
	}
	if err != nil || obj == nil {
		return failure("MalformedPolicyDocumentException", "The policy document is malformed.")
	}
	return nil
}

func (s *Service) registerPolicies() {
	for _, name := range []string{"EnablePolicyType", "DisablePolicyType"} {
		s.operation(name, manager, true, func(_ context.Context, st *state, in *input) (object, error) {
			if in.RootId != st.Root.Id {
				return nil, missing("Root")
			}
			if !supportedPolicy(in.PolicyType) {
				return nil, invalid()
			}
			if st.Organization.FeatureSet != "ALL" {
				return nil, failure("AllFeaturesRequiredException", "The organization must have all features enabled.")
			}
			enable := name == "EnablePolicyType"
			if !enable && !st.Enabled[in.PolicyType] {
				return nil, failure("PolicyTypeNotEnabledException", "The policy type isn't enabled.")
			}
			if st.Enabled[in.PolicyType] != enable {
				st.Enabled[in.PolicyType] = enable
				for _, attached := range st.Attachments {
					if enable {
						if id := defaults[in.PolicyType]; id != "" {
							attached[id] = true
						}
					} else {
						for id := range attached {
							if st.Policies[id].PolicySummary.Type == in.PolicyType {
								delete(attached, id)
							}
						}
					}
				}
			}
			types := []policyType{}
			for _, kind := range keys(st.Enabled) {
				if st.Enabled[kind] {
					types = append(types, policyType{kind, "ENABLED"})
				}
			}
			return object{"Root": object{"Id": st.Root.Id, "Name": st.Root.Name, "Arn": st.Root.Arn, "PolicyTypes": types}}, nil
		})
	}
	s.operation("CreatePolicy", manager, true, func(_ context.Context, st *state, in *input) (object, error) {
		if !supportedPolicy(in.Type) || in.Name == "" || len(in.Name) > 128 {
			return nil, invalid()
		}
		if st.Organization.FeatureSet != "ALL" {
			return nil, failure("AllFeaturesRequiredException", "The organization must have all features enabled.")
		}
		if err := validateContent(in.Type, in.Content); err != nil {
			return nil, err
		}
		if st.duplicatePolicy(in.Type, in.Name, "") {
			return nil, failure("DuplicatePolicyException", "A policy with that name already exists.")
		}
		id := fmt.Sprintf("p-%08x", st.next())
		p := &orgPolicy{policySummary{entity{id, st.arn("policy", strings.ToLower(in.Type)+"/"+id), in.Name}, description(in.Description), in.Type, false}, in.Content}
		st.Policies[id] = p
		st.Tags[id] = tagMap(in.Tags)
		return object{"Policy": p}, nil
	})
	for _, name := range []string{"DescribePolicy", "UpdatePolicy", "DeletePolicy"} {
		scope := manager
		if name == "DescribePolicy" {
			scope = member
		}
		s.operation(name, scope, scope == manager, func(_ context.Context, st *state, in *input) (object, error) {
			p := st.Policies[in.PolicyId]
			if p == nil {
				return nil, missing("Policy")
			}
			if name != "DescribePolicy" && p.PolicySummary.AwsManaged {
				return nil, failure("AccessDeniedException", "AWS managed policies cannot be modified.")
			}
			switch name {
			case "UpdatePolicy":
				if in.Name != "" {
					if st.duplicatePolicy(p.PolicySummary.Type, in.Name, in.PolicyId) {
						return nil, failure("DuplicatePolicyException", "A policy with that name already exists.")
					}
					p.PolicySummary.Name = in.Name
				}
				if in.Description != nil {
					p.PolicySummary.Description = *in.Description
				}
				if in.Content != "" {
					if err := validateContent(p.PolicySummary.Type, in.Content); err != nil {
						return nil, err
					}
					p.Content = in.Content
				}
			case "DeletePolicy":
				for _, attached := range st.Attachments {
					if attached[in.PolicyId] {
						return nil, failure("PolicyInUseException", "The policy is still attached to a target.")
					}
				}
				delete(st.Policies, in.PolicyId)
				delete(st.Tags, in.PolicyId)
				return object{}, nil
			}
			return object{"Policy": p}, nil
		})
	}
	for _, name := range []string{"AttachPolicy", "DetachPolicy"} {
		s.operation(name, manager, true, func(_ context.Context, st *state, in *input) (object, error) {
			p := st.Policies[in.PolicyId]
			if p == nil {
				return nil, missing("Policy")
			}
			attached := st.Attachments[in.TargetId]
			if attached == nil {
				return nil, missing("Target")
			}
			kind := p.PolicySummary.Type
			if !st.Enabled[kind] {
				return nil, failure("PolicyTypeNotEnabledException", "The policy type isn't enabled.")
			}
			if name == "AttachPolicy" {
				if attached[in.PolicyId] {
					return nil, failure("DuplicatePolicyAttachmentException", "The policy is already attached to the target.")
				}
				attached[in.PolicyId] = true
			} else {
				if !attached[in.PolicyId] {
					return nil, failure("PolicyNotAttachedException", "The policy isn't attached to the target.")
				}
				if kind == rcp && p.PolicySummary.AwsManaged {
					return nil, failure("AccessDeniedException", "RCPFullAWSAccess cannot be detached.")
				}
				if kind == scp {
					count := 0
					for id := range attached {
						if st.Policies[id].PolicySummary.Type == scp {
							count++
						}
					}
					if count == 1 {
						return nil, failure("ConstraintViolationException", "The target must have at least one service control policy.")
					}
				}
				delete(attached, in.PolicyId)
			}
			return object{}, nil
		})
	}
	for _, name := range []string{"ListPolicies", "ListPoliciesForTarget"} {
		s.operation(name, manager, false, func(_ context.Context, st *state, in *input) (object, error) {
			var filter string
			if json.Unmarshal(in.Filter, &filter) != nil || !supportedPolicy(filter) {
				return nil, invalid()
			}
			if name == "ListPoliciesForTarget" && st.Attachments[in.TargetId] == nil {
				return nil, missing("Target")
			}
			items := []policySummary{}
			for _, id := range keys(st.Policies) {
				p := st.Policies[id].PolicySummary
				if p.Type == filter && (name == "ListPolicies" || st.Attachments[in.TargetId][id]) {
					items = append(items, p)
				}
			}
			return page(in, "Policies", items)
		})
	}
	s.operation("ListTargetsForPolicy", manager, false, func(_ context.Context, st *state, in *input) (object, error) {
		if st.Policies[in.PolicyId] == nil {
			return nil, missing("Policy")
		}
		items := []object{}
		for _, id := range keys(st.Attachments) {
			if !st.Attachments[id][in.PolicyId] {
				continue
			}
			e, _ := st.target(id)
			kind := "ORGANIZATIONAL_UNIT"
			switch {
			case id == st.Root.Id:
				kind = "ROOT"
			case st.Accounts[id] != nil:
				kind = "ACCOUNT"
			}
			items = append(items, object{"TargetId": id, "Arn": e.Arn, "Name": e.Name, "Type": kind})
		}
		return page(in, "Targets", items)
	})
	s.operation("DescribeEffectivePolicy", member, false, func(ctx context.Context, st *state, in *input) (object, error) {
		if in.PolicyType != tagPolicy {
			return nil, invalid()
		}
		target := in.TargetId
		if target == "" {
			target = protocol.CallerFrom(ctx).Account
		}
		if st.Accounts[target] == nil {
			return nil, missing("Target")
		}
		if caller := protocol.CallerFrom(ctx).Account; caller != target && caller != st.Organization.MasterAccountId {
			return nil, failure("AccessDeniedException", "You don't have permissions to access this resource.")
		}
		doc := object{}
		for _, id := range st.lineage(target) {
			for _, pid := range keys(st.Attachments[id]) {
				p := st.Policies[pid]
				if p.PolicySummary.Type == tagPolicy {
					var next object
					if err := json.Unmarshal([]byte(p.Content), &next); err != nil {
						return nil, err
					}
					mergeTagPolicy(doc, next)
				}
			}
		}
		if len(doc) == 0 {
			return nil, missing("EffectivePolicy")
		}
		data, err := json.Marshal(effectiveTags(doc))
		return object{"EffectivePolicy": object{"PolicyContent": string(data), "PolicyType": tagPolicy, "TargetId": target, "LastUpdatedTimestamp": st.TagPolicyUpdated}}, err
	})
}

func (st *state) duplicatePolicy(kind, name, except string) bool {
	for id, p := range st.Policies {
		if id != except && p.PolicySummary.Type == kind && p.PolicySummary.Name == name {
			return true
		}
	}
	return false
}

func mergeTagPolicy(dst, src object) {
	for _, key := range keys(src) {
		if strings.HasPrefix(key, "@@") {
			continue
		}
		child, ok := src[key].(map[string]any)
		if !ok {
			dst[key] = src[key]
			continue
		}
		value, nested := dst[key].(map[string]any)
		if !nested {
			value = object{}
		}
		if allowed, ok := value["@@operators_allowed_for_child_policies"].([]any); ok {
			child = filterOperators(child, allowed)
		}
		mergeTagPolicy(value, child)
		for _, op := range []string{"@@assign", "@@append", "@@remove", "@@operators_allowed_for_child_policies"} {
			entry, ok := child[op]
			if !ok {
				continue
			}
			switch op {
			case "@@append", "@@remove":
				existing, _ := value["@@assign"].([]any)
				incoming, _ := entry.([]any)
				contains := func(items []any, item any) bool {
					return slices.ContainsFunc(items, func(other any) bool {
						return reflect.DeepEqual(item, other)
					})
				}
				if op == "@@append" {
					for _, item := range incoming {
						if !contains(existing, item) {
							existing = append(existing, item)
						}
					}
				} else {
					existing = slices.DeleteFunc(existing, func(item any) bool { return contains(incoming, item) })
				}
				value["@@assign"] = existing
			default:
				value[op] = entry
			}
		}
		dst[key] = value
	}
}

// effectiveTags strips inheritance operators from the assembled documents.
func effectiveTags(tree object) object {
	result := object{}
	for key, value := range tree {
		if strings.HasPrefix(key, "@@") {
			continue
		}
		if node, ok := value.(map[string]any); ok {
			if assigned, ok := node["@@assign"]; ok {
				result[key] = assigned
			} else {
				result[key] = effectiveTags(node)
			}
		} else {
			result[key] = value
		}
	}
	return result
}

func filterOperators(src object, allowed []any) object {
	result := object{}
	for key, value := range src {
		if !strings.HasPrefix(key, "@@") {
			result[key] = value
			continue
		}
		for _, op := range allowed {
			if op == key || op == "@@all" {
				result[key] = value
				break
			}
		}
	}
	return result
}

func description(value *string) string {
	if value != nil {
		return *value
	}
	return ""
}

package iampolicy

import (
	"context"
	"slices"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/protobuf/proto"
)

// ModifiedRoles returns the roles with added or removed grants. A change to
// a binding's condition is both a removal and an addition for that role.
func ModifiedRoles(before, after *iampb.Policy) []string {
	type grant struct{ role, member, condition string }
	grants := func(policy *iampb.Policy) map[grant]bool {
		out := map[grant]bool{}
		for _, b := range policy.GetBindings() {
			var condition []byte
			if b.GetCondition() != nil {
				condition, _ = proto.MarshalOptions{Deterministic: true}.Marshal(b.GetCondition())
			}
			for _, member := range b.GetMembers() {
				out[grant{b.GetRole(), member, string(condition)}] = true
			}
		}
		return out
	}
	a, b := grants(before), grants(after)
	changed := map[string]bool{}
	for g := range a {
		if !b[g] {
			changed[g.role] = true
		}
	}
	for g := range b {
		if !a[g] {
			changed[g.role] = true
		}
	}
	roles := make([]string, 0, len(changed))
	for role := range changed {
		roles = append(roles, role)
	}
	slices.Sort(roles)
	return roles
}

type checkedPolicyKey struct{}
type checkedPolicy struct{ etag []byte }

// WithPolicyCheck lets the guard record the policy it authorized a change
// against, including for gRPC where authorization decodes a separate message.
func WithPolicyCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkedPolicyKey{}, new(checkedPolicy))
}

func RecordPolicyCheck(ctx context.Context, etag []byte) {
	if checked, ok := ctx.Value(checkedPolicyKey{}).(*checkedPolicy); ok {
		checked.etag = etag
	}
}

func policyCheck(ctx context.Context) []byte {
	if checked, ok := ctx.Value(checkedPolicyKey{}).(*checkedPolicy); ok {
		return checked.etag
	}
	return nil
}

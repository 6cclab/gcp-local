package gke

import (
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/genproto/googleapis/type/expr"
)

// A pod gets the Google service account's token only when its Kubernetes
// service account, in that namespace and project, holds
// roles/iam.workloadIdentityUser without a condition.
func TestWorkloadBinding(t *testing.T) {
	member := "serviceAccount:p.svc.id.goog[apps/web]"
	policy := func(role, m string, cond *expr.Expr) *iampb.Policy {
		return &iampb.Policy{Bindings: []*iampb.Binding{{Role: role, Members: []string{m}, Condition: cond}}}
	}
	for _, tc := range []struct {
		name   string
		policy *iampb.Policy
		want   bool
	}{
		{"bound", policy("roles/iam.workloadIdentityUser", member, nil), true},
		{"other role", policy("roles/iam.serviceAccountUser", member, nil), false},
		{"other namespace", policy("roles/iam.workloadIdentityUser", "serviceAccount:p.svc.id.goog[other/web]", nil), false},
		{"other project", policy("roles/iam.workloadIdentityUser", "serviceAccount:q.svc.id.goog[apps/web]", nil), false},
		{"conditional", policy("roles/iam.workloadIdentityUser", member, &expr.Expr{Expression: "true"}), false},
		{"no policy", nil, false},
	} {
		if got := workloadBinding(tc.policy, "p", "apps", "web"); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

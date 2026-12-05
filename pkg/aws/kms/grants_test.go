package kms

import "testing"

func TestGrantMatches(t *testing.T) {
	const alice, bob = "arn:aws:iam::000000000000:user/alice", "arn:aws:iam::000000000000:user/bob"
	equals := map[string]any{"EncryptionContextEquals": map[string]any{"app": "a"}}
	subset := map[string]any{"EncryptionContextSubset": map[string]any{"app": "a"}}
	base := grantRec{GrantId: "g1", GranteePrincipal: alice, RetiringPrincipal: bob, Operations: []string{"Decrypt", "RetireGrant"}}
	with := func(c map[string]any) grantRec { g := base; g.Constraints = c; return g }

	tests := []struct {
		name       string
		grant      grantRec
		principals []string
		op         string
		ctx        map[string]string
		grantID    string
		want       bool
	}{
		{"grantee, listed operation", base, []string{alice}, "Decrypt", nil, "", true},
		{"matches on any of the caller's ARNs", base, []string{"arn:aws:sts::000000000000:assumed-role/x/y", alice}, "Decrypt", nil, "", true},
		{"operation not listed", base, []string{alice}, "Encrypt", nil, "", false},
		{"another principal", base, []string{bob}, "Decrypt", nil, "", false},
		{"equals: same context", with(equals), []string{alice}, "Decrypt", map[string]string{"app": "a"}, "", true},
		{"equals: extra key", with(equals), []string{alice}, "Decrypt", map[string]string{"app": "a", "x": "y"}, "", false},
		{"equals: other value", with(equals), []string{alice}, "Decrypt", map[string]string{"app": "b"}, "", false},
		{"equals: no context", with(equals), []string{alice}, "Decrypt", nil, "", false},
		{"subset: extra key is fine", with(subset), []string{alice}, "Decrypt", map[string]string{"app": "a", "x": "y"}, "", true},
		{"subset: key missing", with(subset), []string{alice}, "Decrypt", map[string]string{"x": "y"}, "", false},
		{"retiring principal retires", base, []string{bob}, "RetireGrant", nil, "g1", true},
		{"retiring principal, another grant", base, []string{bob}, "RetireGrant", nil, "g2", false},
		{"grantee with RetireGrant retires", base, []string{alice}, "RetireGrant", nil, "g1", true},
		{"retiring principal can't decrypt", base, []string{bob}, "Decrypt", nil, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := grantMatches(tt.grant, tt.principals, tt.op, tt.ctx, tt.grantID); got != tt.want {
				t.Errorf("grantMatches = %v, want %v", got, tt.want)
			}
		})
	}
}

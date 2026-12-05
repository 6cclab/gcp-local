package eks

import "testing"

// Access entries name an IAM user or role; a caller matches as that user, or
// as any session of that role (the assumed-role ARN STS returns).
func TestSamePrincipal(t *testing.T) {
	for _, test := range []struct {
		principal, caller string
		want              bool
	}{
		{"arn:aws:iam::111111111111:user/alice", "arn:aws:iam::111111111111:user/alice", true},
		{"arn:aws:iam::111111111111:role/admin", "arn:aws:sts::111111111111:assumed-role/admin/session", true},
		{"arn:aws:iam::111111111111:role/team/admin", "arn:aws:sts::111111111111:assumed-role/admin/session", true},
		{"arn:aws:iam::111111111111:user/alice", "arn:aws:iam::111111111111:user/bob", false},
		{"arn:aws:iam::111111111111:role/admin", "arn:aws:sts::222222222222:assumed-role/admin/session", false},
		{"arn:aws:iam::111111111111:role/admin", "arn:aws:sts::111111111111:assumed-role/reader/session", false},
		{"arn:aws:iam::111111111111:user/admin", "arn:aws:sts::111111111111:assumed-role/admin/session", false},
		{"arn:aws:iam::111111111111:role/admin", "arn:aws-cn:sts::111111111111:assumed-role/admin/session", false},
	} {
		if got := samePrincipal(test.principal, test.caller); got != test.want {
			t.Errorf("samePrincipal(%q, %q) = %v, want %v", test.principal, test.caller, got, test.want)
		}
	}
}

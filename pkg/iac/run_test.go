package iac

import "testing"

func TestTarget(t *testing.T) {
	tests := []struct {
		args         []string
		sub, wantDir string
	}{
		{[]string{"apply", "-auto-approve"}, "apply", "."},
		{[]string{"-chdir=infra", "plan"}, "plan", "infra"},
		{[]string{"-no-color"}, "", "."},
	}
	for _, tt := range tests {
		if sub, dir := Target(tt.args); sub != tt.sub || dir != tt.wantDir {
			t.Errorf("%v: got %q %q", tt.args, sub, dir)
		}
	}
}

package iac

import "testing"

func TestHelpOnly(t *testing.T) {
	for _, args := range [][]string{nil, {"-h"}, {"-help"}, {"--help"}} {
		if !HelpOnly(args) {
			t.Errorf("%q isn't asking for help?", args)
		}
	}
	for _, args := range [][]string{{"plan"}, {"plan", "-help"}, {"-chdir=infra", "--help"}, {"version"}} {
		if HelpOnly(args) {
			t.Errorf("%q only asks for help?", args)
		}
	}
}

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

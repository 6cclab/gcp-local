package ssm

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckName(t *testing.T) {
	deep := strings.Repeat("/l", 15)
	cases := []struct {
		name string
		code string // "" for valid
	}{
		{"/app/db/password", ""},
		{"app-db.password_1", ""},
		{"/a", ""},
		{deep, ""},
		{deep + "/l", "HierarchyLevelLimitExceededException"},
		{"", "ValidationException"},
		{"/app//db", "ValidationException"},
		{"/app/db/", "ValidationException"},
		{"/app/with space", "ValidationException"},
		{"/app/ü", "ValidationException"},
		{"ssm-thing", "ValidationException"},
		{"/AWS/x", "ValidationException"},
		{"/app/aws/ok", ""}, // the prefix rule is for the first level only
		{"/" + strings.Repeat("a", 1011), "ValidationException"},
	}
	for _, tc := range cases {
		err := checkName(tc.name)
		got := ""
		if err != nil {
			got = err.(interface{ Error() string }).Error()
			got, _, _ = strings.Cut(got, ":")
		}
		if got != tc.code {
			t.Errorf("checkName(%.30q) = %q, want %q", tc.name, got, tc.code)
		}
	}
}

func TestParameterARNHasNoDoubleSlash(t *testing.T) {
	for name, want := range map[string]string{
		"/app/db": "arn:aws:ssm:eu-west-1:111111111111:parameter/app/db",
		"app":     "arn:aws:ssm:eu-west-1:111111111111:parameter/app",
	} {
		if got := parameterARN("eu-west-1", "111111111111", name); got != want {
			t.Errorf("parameterARN(%q) = %s, want %s", name, got, want)
		}
	}
}

func TestSplitSelectorAndCandidates(t *testing.T) {
	cases := []struct{ ref, name, sel string }{
		{"/a/b", "/a/b", ""},
		{"/a/b:3", "/a/b", "3"},
		{"/a/b:prod", "/a/b", "prod"},
		{"arn:aws:ssm:us-east-1:111111111111:parameter/a/b", "arn:aws:ssm:us-east-1:111111111111:parameter/a/b", ""},
		{"arn:aws:ssm:us-east-1:111111111111:parameter/a/b:7", "arn:aws:ssm:us-east-1:111111111111:parameter/a/b", "7"},
	}
	for _, tc := range cases {
		name, sel := splitSelector(tc.ref)
		if name != tc.name || sel != tc.sel {
			t.Errorf("splitSelector(%q) = %q, %q", tc.ref, name, sel)
		}
	}
	if got := nameCandidates("arn:aws:ssm:us-east-1:111111111111:parameter/a/b"); !slices.Equal(got, []string{"/a/b", "a/b"}) {
		t.Errorf("candidates = %v", got)
	}
	if got := nameCandidates("/a/b"); !slices.Equal(got, []string{"/a/b"}) {
		t.Errorf("candidates of a name = %v", got)
	}
}

func TestValidLabel(t *testing.T) {
	for l, want := range map[string]bool{
		"prod": true, "v1.2-rc_1": true, "1abc": false, "aws-x": false, "SSMy": false, "": false,
		"has space": false, strings.Repeat("a", 100): true, strings.Repeat("a", 101): false,
	} {
		if got := validLabel(l); got != want {
			t.Errorf("validLabel(%.20q) = %v, want %v", l, got, want)
		}
	}
}

func TestInPath(t *testing.T) {
	cases := []struct {
		name, path string
		rec, want  bool
	}{
		{"/a/x", "/a", false, true},
		{"/a/x/y", "/a", false, false},
		{"/a/x/y", "/a", true, true},
		{"/ab/x", "/a", true, false},
		{"/a", "/a", true, false},
		{"/a/x", "/a/", false, true},
		{"/x", "/", false, true},
		{"/x/y", "/", false, false},
		{"/x/y", "/", true, true},
	}
	for _, tc := range cases {
		if got := inPath(tc.name, tc.path, tc.rec); got != tc.want {
			t.Errorf("inPath(%q, %q, %v) = %v, want %v", tc.name, tc.path, tc.rec, got, tc.want)
		}
	}
}

func TestMatchFilter(t *testing.T) {
	p := paramView{Name: "/app/db/url", Type: "SecureString", KeyID: "alias/x", Tier: "Standard", DataType: "text",
		Labels: []string{"prod"}, Tags: []Tag{{"env", "prod"}}}
	cases := []struct {
		f    ParameterFilter
		want bool
	}{
		{ParameterFilter{Key: "Name", Option: "Equals", Values: []string{"/app/db/url"}}, true},
		{ParameterFilter{Key: "Name", Option: "Equals", Values: []string{"app/db/url"}}, true}, // leading slash doesn't matter
		{ParameterFilter{Key: "Name", Option: "BeginsWith", Values: []string{"/app/"}}, true},
		{ParameterFilter{Key: "Name", Option: "Contains", Values: []string{"db"}}, true},
		{ParameterFilter{Key: "Name", Option: "Equals", Values: []string{"/app"}}, false},
		{ParameterFilter{Key: "Type", Values: []string{"String", "SecureString"}}, true},
		{ParameterFilter{Key: "KeyId", Values: []string{"alias/y"}}, false},
		{ParameterFilter{Key: "Label", Values: []string{"prod"}}, true},
		{ParameterFilter{Key: "Path", Option: "OneLevel", Values: []string{"/app/db"}}, true},
		{ParameterFilter{Key: "Path", Option: "OneLevel", Values: []string{"/app"}}, false},
		{ParameterFilter{Key: "Path", Option: "Recursive", Values: []string{"/app"}}, true},
		{ParameterFilter{Key: "tag:env", Values: []string{"prod"}}, true},
		{ParameterFilter{Key: "tag:env", Values: []string{"dev"}}, false},
		{ParameterFilter{Key: "tag:team", Values: []string{"prod"}}, false},
	}
	for _, tc := range cases {
		if got := matchFilter(p, tc.f); got != tc.want {
			t.Errorf("filter %+v = %v, want %v", tc.f, got, tc.want)
		}
	}
}

func TestChooseTier(t *testing.T) {
	big := standardMax + 1
	cases := []struct {
		req, existing string
		size          int
		want          string
		fails         bool
	}{
		{"", "", 10, "Standard", false},
		{"Advanced", "", 10, "Advanced", false},
		{"Intelligent-Tiering", "", 10, "Standard", false},
		{"Intelligent-Tiering", "", big, "Advanced", false},
		{"", "Advanced", 10, "Advanced", false}, // an overwrite keeps the tier
		{"Standard", "Advanced", 10, "", true},  // no downgrade
		{"Standard", "", big, "", true},
		{"", "", big, "", true}, // no tier means Standard: only Intelligent-Tiering upgrades by size
		{"Advanced", "", advancedMax + 1, "", true},
		{"Premium", "", 1, "", true},
	}
	for _, tc := range cases {
		got, err := chooseTier(tc.req, tc.existing, tc.size)
		if (err != nil) != tc.fails || got != tc.want {
			t.Errorf("chooseTier(%q, %q, %d) = %q, %v", tc.req, tc.existing, tc.size, got, err)
		}
	}
}

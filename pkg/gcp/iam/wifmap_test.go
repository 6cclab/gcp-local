package iam

import (
	"reflect"
	"strings"
	"testing"
)

func TestMapAttributes(t *testing.T) {
	assertion := map[string]any{
		"sub": "repo:octo/app:ref:refs/heads/main", "repository": "octo/app", "aud": "x",
		"groups": []any{"dev", "ops"},
		"arn":    "arn:aws:sts::123456789012:assumed-role/deployer/session-1",
	}
	mapping := map[string]string{
		"google.subject":       "assertion.sub",
		"google.groups":        "assertion.groups",
		"attribute.repository": "assertion.repository",
		"attribute.role":       "assertion.arn.extract('assumed-role/{role}/')",
		"attribute.upper_sub":  "google.subject.upperAscii()",
		"attribute.missing":    "assertion.not_in_the_token",
	}
	got, err := MapAttributes(mapping, assertion)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "repo:octo/app:ref:refs/heads/main" || !reflect.DeepEqual(got.Groups, []string{"dev", "ops"}) {
		t.Errorf("subject and groups: %+v", got)
	}
	want := map[string]string{
		"repository": "octo/app", "role": "deployer", "upper_sub": "REPO:OCTO/APP:REF:REFS/HEADS/MAIN",
	}
	if !reflect.DeepEqual(got.Attributes, want) {
		t.Errorf("attributes %v, want %v (a claim the token lacks is left out)", got.Attributes, want)
	}
}

func TestMapAttributesErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		mapping   map[string]string
		assertion map[string]any
		want      string
	}{
		"no subject mapping":    {map[string]string{"attribute.a": "assertion.a"}, nil, "no google.subject"},
		"subject claim missing": {map[string]string{"google.subject": "assertion.sub"}, map[string]any{}, "google.subject (assertion.sub) couldn't be mapped"},
		"subject empty":         {map[string]string{"google.subject": "assertion.sub"}, map[string]any{"sub": ""}, "produced no value"},
		"subject too long":      {map[string]string{"google.subject": "assertion.sub"}, map[string]any{"sub": strings.Repeat("x", 128)}, "128 bytes"},
		"attribute too long": {map[string]string{"google.subject": "assertion.sub", "attribute.long": "assertion.sub"},
			map[string]any{"sub": strings.Repeat("x", 128)}, "128 bytes"},
	} {
		if _, err := MapAttributes(tc.mapping, tc.assertion); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestCheckCondition(t *testing.T) {
	assertion := map[string]any{"repository": "octo/app", "ref": "refs/heads/main"}
	m := Mapped{Subject: "s", Attributes: map[string]string{"repository": "octo/app"}}
	for cond, want := range map[string]bool{
		"":                                     true,
		"assertion.repository == 'octo/app'":   true,
		"assertion.repository == 'octo/other'": false,
		"assertion.ref.startsWith('refs/heads/') && attribute.repository == 'octo/app'": true,
		"google.subject == 's'":   true,
		"assertion.absent == 'x'": false, // a claim the token lacks refuses it
		"assertion.repository":    false, // not a boolean
		"has(assertion.absent)":   false,
		"!has(assertion.absent)":  true,
	} {
		if got := CheckCondition(cond, assertion, m); got != want {
			t.Errorf("%q = %v, want %v", cond, got, want)
		}
	}
}

func TestValidateMappingAndCondition(t *testing.T) {
	if err := validateMapping(map[string]string{"google.subject": "assertion.sub", "attribute.a": "assertion.a"}); err != nil {
		t.Error(err)
	}
	for _, bad := range []map[string]string{
		{"subject": "assertion.sub"},
		{"google.subject": "assertion.("},
		{"attribute.bad key": "assertion.a"},
	} {
		if err := validateMapping(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if err := validateCondition("assertion.sub == "); err == nil {
		t.Error("a condition that doesn't compile was accepted")
	}
}

func TestPrincipalNames(t *testing.T) {
	member, sets := PrincipalNames("123456789012", "ci-pool", Mapped{
		Subject: "octo/app", Groups: []string{"dev"}, Attributes: map[string]string{"repo": "octo/app", "env": "prod"},
	})
	base := "iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/ci-pool"
	if member != "principal://"+base+"/subject/octo/app" {
		t.Errorf("member %s", member)
	}
	want := []string{
		"principalSet://" + base + "/*",
		"principalSet://" + base + "/group/dev",
		"principalSet://" + base + "/attribute.env/prod",
		"principalSet://" + base + "/attribute.repo/octo/app",
	}
	if !reflect.DeepEqual(sets, want) {
		t.Errorf("sets %v, want %v", sets, want)
	}
}

func TestParseWIFPath(t *testing.T) {
	const pools = "projects/p/locations/global/workloadIdentityPools"
	for path, want := range map[string]wifPath{
		pools:                                   {Project: "p"},
		pools + "/ci":                           {Project: "p", Pool: "ci"},
		pools + "/ci:undelete":                  {Project: "p", Pool: "ci", Verb: "undelete"},
		pools + "/ci/providers":                 {Project: "p", Pool: "ci", Providers: true},
		pools + "/ci/providers/gh":              {Project: "p", Pool: "ci", Provider: "gh"},
		pools + "/ci/providers/gh:undelete":     {Project: "p", Pool: "ci", Provider: "gh", Verb: "undelete"},
		pools + "/ci/operations/o1":             {Project: "p", Pool: "ci", Operation: "o1"},
		pools + "/ci/providers/gh/operations/o": {Project: "p", Pool: "ci", Provider: "gh", Operation: "o"},
	} {
		got, ok := parseWIFPath(path)
		if !ok || got != want {
			t.Errorf("%s: %+v %v, want %+v", path, got, ok, want)
		}
	}
	for _, bad := range []string{"projects/p/locations/us/workloadIdentityPools", "projects/p/serviceAccounts/x", pools + ":undelete", pools + "/ci:delete", pools + "/ci/providers/gh/keys"} {
		if _, ok := parseWIFPath(bad); ok {
			t.Errorf("%s accepted", bad)
		}
	}
}

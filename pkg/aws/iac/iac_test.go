package iac

import (
	"strings"
	"testing"
)

func TestUsesAWS(t *testing.T) {
	cases := []struct {
		doc  string
		want bool
	}{
		{`{"provider_schemas":{"registry.terraform.io/hashicorp/aws":{}}}`, true},
		{`{"provider_schemas":{"registry.opentofu.org/hashicorp/aws":{}}}`, true},
		{`{"provider_schemas":{"registry.terraform.io/hashicorp/google":{}}}`, false},
		{`{"provider_schemas":{"registry.terraform.io/someone/aws":{}}}`, false},
		{`{}`, false},
	}
	for _, c := range cases {
		got, err := UsesAWS([]byte(c.doc))
		if err != nil || got != c.want {
			t.Errorf("UsesAWS(%s) = %v, %v; want %v", c.doc, got, err, c.want)
		}
	}
	if _, err := UsesAWS([]byte("not json")); err == nil {
		t.Error("UsesAWS accepted a broken document")
	}
}

func TestOverride(t *testing.T) {
	backendOnly := string(Override(false))
	if !strings.HasPrefix(backendOnly, Header) || !strings.Contains(backendOnly, `path = "aws-local.tfstate"`) {
		t.Errorf("override without the provider:\n%s", backendOnly)
	}
	if strings.Contains(backendOnly, "provider") {
		t.Errorf("override names a provider the config doesn't use:\n%s", backendOnly)
	}
	full := string(Override(true))
	for _, want := range []string{`provider "aws" {`, `access_key                  = "test"`, `s3_use_path_style           = true`, "endpoints {}"} {
		if !strings.Contains(full, want) {
			t.Errorf("override lacks %q:\n%s", want, full)
		}
	}
}

package gcplocal

import (
	"strings"
	"testing"
)

func TestOrganizationConfig(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	cfg, err := LoadFile(writeConfig(t, `{}`))
	if err != nil || cfg.Organization.ID != "" {
		t.Fatalf("default: %+v, %v", cfg.Organization, err)
	}
	cfg, err = LoadFile(writeConfig(t, `{"organization": {"id": "123456789012", "display_name": "example.com"}}`))
	if err != nil || cfg.Organization.ID != "123456789012" || cfg.Organization.DisplayName != "example.com" {
		t.Fatalf("set: %+v, %v", cfg.Organization, err)
	}
	for name, body := range map[string]string{
		"no name":        `{"organization": {"id": "123456789012"}}`,
		"no id":          `{"organization": {"display_name": "example.com"}}`,
		"id not numeric": `{"organization": {"id": "acme", "display_name": "example.com"}}`,
		"leading zero":   `{"organization": {"id": "0123", "display_name": "example.com"}}`,
	} {
		if _, err := LoadFile(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), "organization.") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

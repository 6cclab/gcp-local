package iac

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The schema is read once, and again only when init could have changed it:
// another lock file, other installed providers, or another binary.
func TestProviderSchemaIsReadOnceUntilProvidersChange(t *testing.T) {
	dir, bin := t.TempDir(), filepath.Join(t.TempDir(), "terraform")
	calls := filepath.Join(t.TempDir(), "calls")
	os.WriteFile(bin, []byte("#!/bin/sh\necho x >> "+calls+"\necho '{\"schema\":1}'\n"), 0o755)
	provider := filepath.Join(dir, ".tf-data", "providers", "registry.terraform.io", "hashicorp", "aws", "6.0.0", "darwin_arm64")
	os.MkdirAll(provider, 0o755)
	os.WriteFile(filepath.Join(provider, "terraform-provider-aws"), []byte("v6.0.0"), 0o755)
	os.WriteFile(filepath.Join(dir, ".terraform.lock.hcl"), []byte("v6.0.0"), 0o644)

	read := func(want int) {
		t.Helper()
		out, err := ProviderSchema(bin, dir, ".tf-data", nil)
		if err != nil || strings.TrimSpace(string(out)) != `{"schema":1}` {
			t.Fatalf("ProviderSchema = %q, %v", out, err)
		}
		got, _ := os.ReadFile(calls)
		if n := strings.Count(string(got), "x"); n != want {
			t.Fatalf("terraform ran %d times, want %d", n, want)
		}
	}
	read(1)
	read(1)
	os.WriteFile(filepath.Join(dir, ".terraform.lock.hcl"), []byte("v6.1.0"), 0o644)
	read(2)
	read(2)
	newer := filepath.Join(dir, ".tf-data", "providers", "registry.terraform.io", "hashicorp", "aws", "6.1.0", "darwin_arm64")
	os.MkdirAll(newer, 0o755)
	os.WriteFile(filepath.Join(newer, "terraform-provider-aws"), []byte("v6.1.0"), 0o755)
	read(3)
	later := time.Now().Add(time.Minute)
	os.Chtimes(bin, later, later)
	read(4)
}

// Terraform's own message comes back when it can't read the schema.
func TestProviderSchemaReturnsTerraformsMessage(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "terraform")
	os.WriteFile(bin, []byte("#!/bin/sh\necho 'Error: Inconsistent dependency lock file' >&2\nexit 1\n"), 0o755)
	_, err := ProviderSchema(bin, t.TempDir(), ".tf-data", nil)
	if err == nil || err.Error() != "Error: Inconsistent dependency lock file" {
		t.Fatalf("err = %v", err)
	}
}

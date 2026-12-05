package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "secrets", resources: 13,
		imports: []importCheck{
			// The real key id and the secret's full ARN are random, so
			// the table can't name them: TestSecretsImportByRandomIDs
			// imports those. A key by alias stays the same on every run.
			{"aws_kms_key.app", "alias/app-secrets", []string{"Encrypts the app's secrets", "rotation_period_in_days", "180"}},
			{"aws_ssm_parameter.api_key", "/billing/api-key", []string{"SecureString", "Key for the payments provider"}},
			{"aws_ssm_parameter.hosts", "/billing/allowed-hosts", []string{"StringList"}},
		},
	})
}

// The key id and the secret's ARN suffix are random, so the shared flow
// can't name them in its table: this applies the example, then imports each
// by the id Terraform printed.
func TestSecretsImportByRandomIDs(t *testing.T) {
	for _, tool := range []string{"terraform", "tofu"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			inst := startInstance(t)
			inst.env = append(inst.env, tfEnv(t, tool)...)
			dir := t.TempDir()
			copyDir(t, filepath.Join("..", "..", "examples", "aws", "terraform", "secrets"), dir)
			tf := func(args ...string) string {
				t.Helper()
				out, err := inst.run(t, dir, append([]string{tool}, args...)...)
				if err != nil {
					t.Fatalf("%s %s: %v\n%s", tool, strings.Join(args, " "), err, out)
				}
				return out
			}
			tf("init", "-no-color", "-input=false")
			tf("apply", "-auto-approve", "-no-color", "-input=false")
			keyID := strings.TrimSpace(tf("output", "-raw", "key_id"))
			secretARN := strings.TrimSpace(tf("output", "-raw", "secret_arn"))
			if !strings.HasPrefix(secretARN, "arn:aws:secretsmanager:eu-west-1:000000000000:secret:app/db-password-") {
				t.Fatalf("secret arn = %q", secretARN)
			}
			if got := strings.TrimSpace(tf("output", "-raw", "db_username")); got != "billing" {
				t.Errorf("secret read back through the data source = %q", got)
			}
			if got := strings.TrimSpace(tf("output", "-raw", "api_key_matches")); got != "true" {
				t.Errorf("SecureString read back through the data source: api_key_matches = %q", got)
			}
			grantID := strings.TrimSpace(tf("output", "-raw", "grant_import_id"))
			for addr, id := range map[string]string{
				"aws_kms_key.app":                       keyID,
				"aws_secretsmanager_secret.db":          secretARN,
				"aws_secretsmanager_secret_rotation.db": secretARN,
				"aws_kms_grant.rotator":                 grantID,
			} {
				tf("state", "rm", addr)
				tf("import", "-no-color", "-input=false", addr, id)
			}
			if out, err := inst.run(t, dir, tool, "plan", "-detailed-exitcode", "-no-color", "-input=false"); err != nil {
				t.Errorf("plan after import by id isn't empty (%v):\n%s", err, out)
			}
			tf("destroy", "-auto-approve", "-no-color", "-input=false")
			if _, err := os.Stat(filepath.Join(dir, ".terraform")); !os.IsNotExist(err) {
				t.Errorf(".terraform was created in the user's directory: %v", err)
			}
		})
	}
}

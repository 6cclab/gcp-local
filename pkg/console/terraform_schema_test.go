package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTerraformProviderSchema(t *testing.T) {
	for _, tc := range []struct{ cloud, provider, resource string }{
		{"gcp", "google-beta", "google_cloud_run_v2_service"},
		{"aws", "aws", "aws_lambda_function"},
	} {
		t.Run(tc.cloud, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			dataDir := ".terraform-" + tc.cloud + "-local"
			stateFile := tc.cloud + "-local.tfstate"
			if err := os.Mkdir(filepath.Join(dir, dataDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := RecordTerraformDir(home, dir); err != nil {
				t.Fatal(err)
			}
			source := "registry.terraform.io/hashicorp/" + tc.provider
			schema := strings.NewReplacer("SOURCE", source, "RESOURCE", tc.resource).Replace(`{
			 "provider_schemas":{"SOURCE":{"resource_schemas":{"RESOURCE":{"block":{
			  "attributes":{"id":{"type":"string","computed":true},"value":{"type":"string","sensitive":true},"password":{"write_only":true}},
			  "block_types":{"template":{"nesting_mode":"list","block":{"attributes":{"token":{"sensitive":true},"name":{"optional":true}}}}},
			  "description":"discard this"
			 }}}}}
			}`)
			if err := RecordTerraformSchema(dir, dataDir, []byte(schema)); err != nil {
				t.Fatal(err)
			}
			state := strings.NewReplacer("SOURCE", source, "RESOURCE", tc.resource).Replace(`{"version":4,"resources":[{
			 "mode":"managed","type":"RESOURCE","name":"test","provider":"provider[\"SOURCE\"].alias",
			 "instances":[{"attributes":{"id":"test","value":"redact","password":"redact","template":[{"token":"redact","name":"keep"}]}}]
			}]}`)
			if err := os.WriteFile(filepath.Join(dir, stateFile), []byte(state), 0o600); err != nil {
				t.Fatal(err)
			}
			rs, errs := ReadTerraform(home, stateFile)
			if len(errs) != 0 || len(rs) != 1 || rs[0].Schema == nil {
				t.Fatalf("resources = %+v, errors = %v", rs, errs)
			}
			raw, err := json.Marshal(rs[0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "redact") || strings.Contains(string(raw), "discard this") {
				t.Fatalf("unexpected resource data: %s", raw)
			}
			if !rs[0].Schema.Attributes["id"].Computed || rs[0].Schema.BlockTypes["template"].NestingMode != "list" {
				t.Fatalf("missing schema metadata: %s", raw)
			}
			if !strings.Contains(string(raw), `"template":[{"name":"keep"}]`) {
				t.Fatalf("public nested value missing: %s", raw)
			}
		})
	}
}

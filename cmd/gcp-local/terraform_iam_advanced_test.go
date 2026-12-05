package main

import "fmt"

func init() {
	examples = append(examples, example{
		dir: "iam-advanced", files: []string{"main.tf"}, resources: 3,
		imports: []importCheck{
			{"google_project_iam_custom_role.secret_reader", "projects/my-project/roles/prodSecretReader", []string{"secretmanager.versions.access"}},
			{"google_project_iam_binding.production", "my-project projects/my-project/roles/prodSecretReader production_secrets", []string{"production_secrets", "user:operator@example.com"}},
			{"google_iam_deny_policy.production", "output.deny_import_id", []string{"secretmanager.googleapis.com/versions.access"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/policies/cloudresourcemanager.googleapis.com%%2Fprojects%%2Fmy-project/denypolicies", base+portIndex("iam"))
		},
		listKey: "policies",
	})
}

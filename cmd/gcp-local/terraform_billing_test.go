package main

import (
	"encoding/json"
	"fmt"
	"testing"
)

func init() {
	examples = append(examples, example{
		dir: "billing", files: []string{"main.tf"}, resources: 6,
		imports: []importCheck{
			{"google_billing_budget.monthly", "output.budget_id", []string{"Team monthly budget", "budget-notifications"}},
			{"google_billing_project_info.linked", "projects/billing-linked", []string{"billing-linked"}},
		},
		afterApply: func(t *testing.T, base int, _ func(string) string) {
			checkTerraformProjectBilling(t, base, true)
		},
		afterImports: func(t *testing.T, base int, run func(...string) string) {
			run("apply", "-auto-approve", "-input=false", "-var=link_project=false")
			checkTerraformProjectBilling(t, base, false)
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/billingAccounts/000000-000000-000000/budgets", base)
		},
		listKey: "budgets",
	})
}

func checkTerraformProjectBilling(t *testing.T, base int, enabled bool) {
	t.Helper()
	var info struct {
		BillingEnabled     bool
		BillingAccountName string
	}
	code, body := httpGet(t, fmt.Sprintf("http://localhost:%d/v1/projects/billing-example/billingInfo", base))
	account := ""
	if enabled {
		account = "billingAccounts/000000-000000-000000"
	}
	if code != 200 || json.Unmarshal([]byte(body), &info) != nil || info.BillingEnabled != enabled || info.BillingAccountName != account {
		t.Fatalf("project billing link: %d %s", code, body)
	}
}

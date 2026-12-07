package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func init() {
	examples = append(examples, example{
		dir: "eventarc", files: []string{"main.tf"}, resources: 13, docker: true,
		imports: []importCheck{
			{"google_eventarc_trigger.orders", "projects/my-project/locations/europe-west1/triggers/orders",
				[]string{`"/orders"`, `"fulfilment"`, `"projects/my-project/topics/orders"`}},
			{"google_eventarc_channel.partner", "projects/my-project/locations/europe-west1/channels/partner-events",
				[]string{`"partner-events"`, `"projects/my-project/locations/europe-west1/providers/datadog"`}},
		},
		applyAfterImport: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/triggers", base+13)
		},
		listKey:    "triggers",
		afterApply: checkEventarcDestinations,
	})
}

// checkEventarcDestinations also checks the audit entry reaches Workflows in the running stack.
func checkEventarcDestinations(t *testing.T, base int, output func(string) string) {
	t.Helper()
	checkEventarc(t, base, output)
	secretURL := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/secrets", base+portIndex("secretmanager"))
	res, err := http.Post(secretURL+"?secretId=terraform-audit", "application/json", strings.NewReader(`{"replication":{"automatic":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	// Terraform doesn't own this secret, so a later example's check that
	// destroy left no secrets would find it.
	defer func() {
		req, _ := http.NewRequest(http.MethodDelete, secretURL+"/terraform-audit", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("delete audited secret: %s", res.Status)
		}
	}()
	var secret struct{ Name string }
	decodeErr := json.NewDecoder(res.Body).Decode(&secret)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || decodeErr != nil || secret.Name == "" {
		t.Fatalf("create audited secret: %s, %v", res.Status, decodeErr)
	}
	res, err = http.Get(fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/workflows/audit-events/executions?view=FULL", base+portIndex("workflows")))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var list struct{ Executions []struct{ Argument string } }
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list.Executions) != 1 || !strings.Contains(list.Executions[0].Argument, secret.Name) {
		urls := []string{
			fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/triggers/secret-created", base+portIndex("eventarc")),
			fmt.Sprintf("http://localhost:%d/_gcp-local/api/v1/projects/my-project/summary", base),
		}
		for _, endpoint := range urls {
			result, err := http.Get(endpoint)
			if err == nil {
				data, _ := io.ReadAll(result.Body)
				result.Body.Close()
				t.Logf("%s: %s", endpoint, data)
			}
		}
		t.Fatalf("audit workflow executions: %+v (HTTP %d)", list, res.StatusCode)
	}
}

package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func init() {
	examples = append(examples, example{
		dir: "logging", files: []string{"main.tf"}, resources: 22,
		config: map[string]any{"organization": map[string]string{"id": "123456789012", "display_name": "example.com"}},
		imports: []importCheck{
			{"google_logging_linked_dataset.payments", "projects/my-project/locations/europe-west1/buckets/payments/links/payments_logs", []string{"payments_logs", "Analytics over the payments log bucket"}},
			{"google_logging_project_sink.payments", "projects/my-project/sinks/payments", []string{`"severity<=DEBUG"`, `"labels.team=\"payments\""`}},
			{"google_logging_metric.payment_errors", "my-project payment-errors", []string{`"EXTRACT(jsonPayload.reason)"`, `"DELTA"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/metrics", base+14)
		},
		listKey:    "metrics",
		afterApply: checkLoggingScopes,
	})
}

func checkLoggingScopes(t *testing.T, base int, output func(string) string) {
	t.Helper()
	checkLogging(t, base, output)
	api := fmt.Sprintf("http://localhost:%d/v2/", base+portIndex("logging"))
	post := func(method, body string) string {
		t.Helper()
		res, err := http.Post(api+method, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", method, res.StatusCode, data)
		}
		return string(data)
	}
	post("entries:write", `{"logName":"projects/logging-central/logs/cloudaudit.googleapis.com%2Factivity","entries":[{"textPayload":"organization audit"}]}`)
	got := post("entries:list", `{"resourceNames":["projects/logging-central/locations/global/buckets/central/views/_AllLogs"]}`)
	if !strings.Contains(got, "card declined") || !strings.Contains(got, "organization audit") {
		t.Fatalf("central log bucket: %s", got)
	}
}

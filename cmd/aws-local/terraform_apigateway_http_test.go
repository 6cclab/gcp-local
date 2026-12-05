package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "apigateway-http", resources: 16,
		imports: []importCheck{
			{"aws_apigatewayv2_api.example", "output:api_id", []string{"http-example", "HTTP"}},
			{"aws_apigatewayv2_stage.default", "output:stage_import_id", []string{"$default", "auto_deploy"}},
		},
		check: func(t *testing.T, inst *instance, tf func(...string) string) {
			api := strings.TrimSpace(tf("output", "-raw", "api_id"))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				inst.url+"/_aws-local/execute-api/"+api+"/jobs", strings.NewReader("from Terraform"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Origin", "https://app.example.test")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != 200 || !strings.Contains(string(body), `"MessageId"`) ||
				resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.test" {
				t.Fatalf("POST /jobs returned %d %v: %s", resp.StatusCode, resp.Header, body)
			}
		},
	})
}

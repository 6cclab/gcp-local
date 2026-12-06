package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/servicediscovery"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "apigateway-http", resources: 25,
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

			// GET /private goes through the VPC link to the Cloud Map
			// service's instance. The instance Terraform made points at a
			// port with nothing behind it, so point it at a backend for
			// the call, then put it back: the next plan must find no drift.
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "private backend: "+r.Method+" "+r.URL.Path)
			}))
			defer backend.Close()
			_, port, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			cm := servicediscovery.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(inst.url),
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
			service := aws.String(strings.TrimSpace(tf("output", "-raw", "private_service_id")))
			register := func(port string) {
				t.Helper()
				if _, err := cm.RegisterInstance(t.Context(), &servicediscovery.RegisterInstanceInput{ServiceId: service, InstanceId: aws.String("backend-1"),
					Attributes: map[string]string{"AWS_INSTANCE_IPV4": "127.0.0.1", "AWS_INSTANCE_PORT": port}}); err != nil {
					t.Fatal(err)
				}
			}
			register(port)
			defer register("8080")
			private, err := http.Get(inst.url + "/_aws-local/execute-api/" + api + "/private")
			if err != nil {
				t.Fatal(err)
			}
			defer private.Body.Close()
			answer, err := io.ReadAll(private.Body)
			if err != nil {
				t.Fatal(err)
			}
			if private.StatusCode != 200 || string(answer) != "private backend: GET /" {
				t.Errorf("GET /private returned %d: %s", private.StatusCode, answer)
			}
		},
	})
}

package aws

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/elbv2"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "elb", resources: 24,
		imports: []importCheck{
			{"aws_lb.app", "output:app_arn", []string{"local-app", "application"}},
			{"aws_lb_listener.http", "output:listener_arn", []string{"fixed-response", "aws-local ALB"}},
			{"aws_lb_listener_rule.ip", "output:ip_rule_arn", []string{"app.example.test", "/ip/*"}},
			{"aws_lb_target_group.ip", "output:ip_group_arn", []string{"local-http", "200-204"}},
		},
		check: func(t *testing.T, inst *instance, tf func(...string) string) {
			arn := strings.TrimSpace(tf("output", "-raw", "listener_arn"))
			endpoints, err := elbEndpoints(t.Context(), inst.url)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(endpoints, func(e elbv2.Endpoint) bool { return e.ListenerArn == arn })
			if i < 0 {
				t.Fatalf("listener %q missing from %v", arn, endpoints)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoints[i].URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != 200 || string(body) != "aws-local ALB" {
				t.Fatalf("ALB returned %d: %s", resp.StatusCode, body)
			}
			out, err := inst.run(t, "", "status")
			if err != nil || !strings.Contains(out, endpoints[i].URL) {
				t.Fatalf("status (%v): %s", err, out)
			}
		},
	})
}

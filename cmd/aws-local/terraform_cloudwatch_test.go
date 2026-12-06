package main

import (
	"strings"
	"testing"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "cloudwatch", resources: 17,
		check: func(t *testing.T, _ *instance, tf func(...string) string) {
			const rule = "aws_cloudwatch_contributor_insight_rule.example"
			tf("state", "rm", rule)
			tf("import", "-no-color", rule, "cloudwatch-example")
			if out := tf("state", "show", "-no-color", rule); !strings.Contains(out, "insight-rule/cloudwatch-example") {
				t.Fatalf("imported insight rule:\n%s", out)
			}
			// The provider omits rule_definition from imported state.
			tf("apply", "-auto-approve", "-no-color", "-input=false")
		},
		imports: []importCheck{
			{"aws_cloudwatch_metric_alarm.lambda_errors", "cloudwatch-lambda-errors", []string{"AWS/Lambda", "Errors"}},
			{"aws_cloudwatch_metric_alarm.math", "cloudwatch-total-failures", []string{"FILL(failures, 0)"}},
			{"aws_cloudwatch_composite_alarm.app", "cloudwatch-app-unhealthy", []string{"cloudwatch-lambda-errors"}},
			{"aws_cloudwatch_metric_stream.example", "cloudwatch-example", []string{"CloudWatchExample", "json"}},
			{"aws_cloudwatch_metric_alarm.anomaly", "cloudwatch-example-anomaly", []string{"ANOMALY_DETECTION_BAND"}},
			{"aws_cloudwatch_dashboard.app", "cloudwatch-example", []string{"Lambda errors"}},
			{"aws_cloudwatch_log_metric_filter.failed", "/aws/lambda/cloudwatch-example:cloudwatch-failures", []string{"CloudWatchExample"}},
		},
	})
}

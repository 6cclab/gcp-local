package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "cloudwatch", resources: 7,
		imports: []importCheck{
			{"aws_cloudwatch_metric_alarm.lambda_errors", "cloudwatch-lambda-errors", []string{"AWS/Lambda", "Errors"}},
			{"aws_cloudwatch_metric_alarm.math", "cloudwatch-total-failures", []string{"FILL(failures, 0)"}},
			{"aws_cloudwatch_composite_alarm.app", "cloudwatch-app-unhealthy", []string{"cloudwatch-lambda-errors"}},
			{"aws_cloudwatch_dashboard.app", "cloudwatch-example", []string{"Lambda errors"}},
			{"aws_cloudwatch_log_metric_filter.failed", "/aws/lambda/cloudwatch-example:cloudwatch-failures", []string{"CloudWatchExample"}},
		},
	})
}

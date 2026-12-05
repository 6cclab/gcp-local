package main

// The CloudWatch Logs, EventBridge and Firehose example, run through the IaC
// acceptance test in terraform_test.go.

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "events", resources: 13,
		imports: []importCheck{
			{"aws_cloudwatch_log_group.app", "/app/web", []string{`"/app/web"`, "retention_in_days", "14"}},
			{"aws_cloudwatch_event_rule.order_placed", "orders/order-placed", []string{`"order-placed"`, `"orders"`}},
			{"aws_kinesis_firehose_delivery_stream.archive", "arn:aws:firehose:eu-west-1:000000000000:deliverystream/orders-archive", []string{`"orders-archive"`, "arn:aws:s3:::events-archive", "GZIP"}},
		},
	})
}

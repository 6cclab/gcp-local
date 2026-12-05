package main

// The messaging example: queues, a dead-letter queue, a FIFO queue, a topic
// and a filtered subscription.
//
// The provider only imports an https queue URL shaped like AWS's; aws-local
// resolves a queue by account and name, so the host needn't be this run's
// instance. Importing changes the queue's id to that URL, and the policy
// resources that use `aws_sqs_queue.x.id` would then be replaced, so only the
// FIFO queue, which nothing refers to, is imported. A subscription isn't
// imported either: Terraform leaves confirmation_timeout_in_minutes and
// endpoint_auto_confirms (settings of the provider, not of the subscription)
// unset on import, so the plan after it always has a change, with AWS too.
func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "messaging", resources: 9,
		imports: []importCheck{
			{"aws_sqs_queue.jobs", "https://sqs.eu-west-1.amazonaws.com/000000000000/jobs.fifo", []string{"fifo_queue", "content_based_deduplication"}},
			{"aws_sns_topic.events", "arn:aws:sns:eu-west-1:000000000000:order-events", []string{`"Order events"`}},
		},
	})
}

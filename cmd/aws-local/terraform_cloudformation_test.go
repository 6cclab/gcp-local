package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "cloudformation", resources: 2,
		imports: []importCheck{
			{"aws_cloudformation_stack.producer", "cloudformation-example", []string{"CAPABILITY_IAM", "QueueURL", "TopicARN"}},
			{"aws_cloudformation_stack.consumer", "cloudformation-consumer", []string{"QueueURL", "cloudformation-example-queue-url"}},
		},
	})
}

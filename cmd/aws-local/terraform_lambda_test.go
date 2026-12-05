package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "lambda", resources: 8,
		imports: []importCheck{
			{"aws_lambda_function.worker", "worker", []string{"python3.13", "platform"}},
			{"aws_lambda_alias.live", "worker/live", []string{"function_version", "live"}},
		},
	})
}

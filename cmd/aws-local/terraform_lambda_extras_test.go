package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "lambda-extras", resources: 6,
		imports: []importCheck{
			{"aws_lambda_layer_version.greeting", "arn:aws:lambda:us-east-1:000000000000:layer:lambda-extras-greeting:1", []string{"Greeting module", "python3.13"}},
			{"aws_lambda_function_url.latest", "lambda-extras-greeting", []string{"https://example.com", "lambda-url."}},
		},
	})
}

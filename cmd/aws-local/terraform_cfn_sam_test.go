package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "cloudformation-sam", resources: 1,
		imports: []importCheck{
			{"aws_cloudformation_stack.sam", "cloudformation-sam-example", []string{"CAPABILITY_IAM", "ApiId", "TableName"}},
		},
	})
}

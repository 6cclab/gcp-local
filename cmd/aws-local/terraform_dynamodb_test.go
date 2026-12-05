package main

// DynamoDB runs in Docker, so this example needs Docker running.
func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "dynamodb", resources: 3,
		imports: []importCheck{
			{"aws_dynamodb_table.orders", "orders", []string{`"by-status"`, `"expires_at"`, `"shop"`, "NEW_AND_OLD_IMAGES"}},
			{"aws_dynamodb_table.sessions", "sessions", []string{"PROVISIONED"}},
		},
	})
}

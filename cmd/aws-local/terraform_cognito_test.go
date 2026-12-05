package main

func init() {
	// Imports aren't checked: a user pool's, client's and group's import IDs
	// hold the pool ID, which Cognito makes up when the pool is created.
	awsExamples = append(awsExamples, awsExample{dir: "cognito", resources: 13})
}

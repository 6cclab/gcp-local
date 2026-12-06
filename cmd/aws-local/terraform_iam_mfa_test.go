package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "iam-mfa", resources: 3,
		imports: []importCheck{
			{"aws_iam_virtual_mfa_device.operator", "arn:aws:iam::000000000000:mfa/people/operator-phone", []string{`"operator-phone"`, `"owner"`}},
		},
	})
}

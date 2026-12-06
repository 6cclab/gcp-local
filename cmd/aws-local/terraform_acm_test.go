package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "acm", resources: 4,
		imports: []importCheck{
			{"aws_acm_certificate.example", "output:certificate_arn", []string{"certificate.example.test", "ISSUED"}},
		},
	})
}

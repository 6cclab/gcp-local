package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "kinesis", resources: 5,
		imports: []importCheck{
			{"aws_kinesis_stream.provisioned", "acme-records", []string{"48", `"KMS"`, `"platform"`, `"IncomingBytes"`}},
			{"aws_kinesis_stream.on_demand", "acme-events", []string{`"ON_DEMAND"`}},
		},
	})
}

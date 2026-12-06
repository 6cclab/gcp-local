package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "ssm", env: dockerEC2Example, resources: 6,
		imports: []importCheck{
			{"aws_ssm_document.hello", "example-ssm-hello", []string{"example-ssm-hello", "Command"}},
			{"aws_ssm_association.hello", "output:association_id", []string{"example-ssm-hello", "rate(30 minutes)"}},
			{"aws_instance.example", "output:instance_id", []string{"example-ssm-managed-instance", "t3.micro"}},
		},
	})
}

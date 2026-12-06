package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "s3-access-points", resources: 6,
		imports: []importCheck{
			{"aws_s3_access_point.internal", "000000000000:acme-records-internal", []string{`"acme-records"`, `"acme-records-internal-000000000000-s3alias"`}},
			{"aws_s3control_access_point_policy.internal", "arn:aws:s3:eu-west-1:000000000000:accesspoint/acme-records-internal", []string{`"s3:GetObject"`}},
		},
	})
}

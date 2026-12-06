package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "s3-advanced", resources: 12,
		imports: []importCheck{
			{"aws_s3_bucket_intelligent_tiering_configuration.logs", "acme-archive:cold-logs", []string{`"ARCHIVE_ACCESS"`, `"DEEP_ARCHIVE_ACCESS"`}},
			{"aws_s3tables_table_bucket.lake", "arn:aws:s3tables:eu-west-1:000000000000:bucket/acme-lake", []string{`"acme-lake"`}},
		},
	})
}

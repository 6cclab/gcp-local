package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "s3", resources: 16,
		imports: []importCheck{
			{"aws_s3_bucket.assets", "acme-assets", []string{`"web"`, "eu-west-1"}},
			{"aws_s3_bucket_cors_configuration.assets", "acme-assets", []string{`"https://app.example.com"`, "3000"}},
			{"aws_s3_access_point.assets", "000000000000:acme-assets-reader", []string{`"acme-assets"`, `"acme-assets-reader-000000000000-s3alias"`}},
			{"aws_s3control_access_point_policy.assets", "arn:aws:s3:eu-west-1:000000000000:accesspoint/acme-assets-reader", []string{`"s3:GetObject"`}},
			// Not aws_s3_object: an import can't read back content, which
			// lives only in the config, so the next plan always rewrites it.
			{"aws_s3_bucket_website_configuration.site", "acme-site", []string{`"index.html"`, `"error.html"`}},
		},
	})
}

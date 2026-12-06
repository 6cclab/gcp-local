package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "organizations", resources: 12,
		imports: []importCheck{
			{"aws_organizations_organization.local", "output:organization_id", []string{`"ALL"`}},
			{"aws_organizations_organizational_unit.development", "output:development_ou_id", []string{`"Development"`}},
			{"aws_organizations_account.development", "output:development_account_id", []string{`"development@example.test"`}},
			{"aws_organizations_policy.protect_buckets", "output:protect_buckets_id", []string{`"ProtectBuckets"`}},
			{"aws_organizations_policy_attachment.protect_buckets", "output:protect_buckets_attachment_id", []string{"policy_id", "target_id"}},
			{"aws_ssoadmin_permission_set.developer", "output:permission_set_id", []string{`"Developer"`}},
			{"aws_ssoadmin_account_assignment.developer", "output:assignment_id", []string{`"USER"`, `"AWS_ACCOUNT"`}},
		},
	})
}

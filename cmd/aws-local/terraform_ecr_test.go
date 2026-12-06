package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "ecr", resources: 6,
		imports: []importCheck{
			{"aws_ecr_repository.app", "team/app", []string{"IMMUTABLE", "AES256", "platform"}},
			{"aws_ecr_lifecycle_policy.app", "team/app", []string{"imageCountMoreThan"}},
			{"aws_ecr_repository_policy.app", "team/app", []string{"ecr:GetDownloadUrlForLayer"}},
			{"aws_ecr_repository_creation_template.mirror", "mirror", []string{"PULL_THROUGH_CACHE", "REPLICATION", "platform"}},
			{"aws_ecr_pull_through_cache_rule.ecr_public", "mirror", []string{"public.ecr.aws"}},
		},
	})
}

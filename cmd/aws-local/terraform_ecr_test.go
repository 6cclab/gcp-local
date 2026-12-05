package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "ecr", resources: 3,
		imports: []importCheck{
			{"aws_ecr_repository.app", "team/app", []string{"IMMUTABLE", "AES256", "platform"}},
			{"aws_ecr_lifecycle_policy.app", "team/app", []string{"imageCountMoreThan"}},
			{"aws_ecr_repository_policy.app", "team/app", []string{"ecr:GetDownloadUrlForLayer"}},
		},
	})
}

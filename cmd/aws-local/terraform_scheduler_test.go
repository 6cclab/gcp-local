package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "scheduler", resources: 9,
		imports: []importCheck{
			{"aws_scheduler_schedule_group.demo", "scheduler-demo", []string{"scheduler-demo", "project"}},
			{"aws_scheduler_schedule.rate", "scheduler-demo/rate", []string{"rate(5 minutes)"}},
			{"aws_scheduler_schedule.cron", "scheduler-demo/cron", []string{"America/New_York", "FLEXIBLE"}},
			{"aws_scheduler_schedule.universal", "scheduler-demo/universal", []string{"aws-sdk:sqs:sendMessage"}},
		},
	})
}

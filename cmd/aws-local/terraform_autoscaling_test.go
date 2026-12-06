package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "autoscaling", resources: 7, env: dockerEC2Example,
		imports: []importCheck{
			{"aws_launch_template.example", "output:launch_template_id", []string{"example-autoscaling", "t3.micro"}},
			{"aws_autoscaling_group.example", "example-autoscaling", []string{"desired_capacity", "2"}},
			{"aws_autoscaling_policy.cpu", "example-autoscaling/target-cpu", []string{"TargetTrackingScaling", "ASGAverageCPUUtilization"}},
			{"aws_autoscaling_policy.backlog", "example-autoscaling/scale-on-backlog", []string{"StepScaling", "ChangeInCapacity"}},
			{"aws_cloudwatch_metric_alarm.backlog", "example-autoscaling-backlog", []string{"Example/Workers", "Backlog"}},
			{"aws_autoscaling_schedule.january", "example-autoscaling/january-capacity", []string{"America/New_York", "0 9 1 1 *"}},
			{"aws_autoscaling_lifecycle_hook.launch", "example-autoscaling/prepare-worker", []string{"autoscaling:EC2_INSTANCE_LAUNCHING", "CONTINUE"}},
		},
	})
}

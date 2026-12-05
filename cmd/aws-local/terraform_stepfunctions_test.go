package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "stepfunctions", resources: 6,
		imports: []importCheck{
			{"aws_sfn_state_machine.workflow", "arn:aws:states:eu-west-1:000000000000:stateMachine:order-workflow", []string{"order-workflow", "workflow-execution", "orders"}},
			{"aws_sfn_activity.review", "arn:aws:states:eu-west-1:000000000000:activity:order-review", []string{"order-review", "orders"}},
			{"aws_sfn_alias.live", "arn:aws:states:eu-west-1:000000000000:stateMachine:order-workflow:live", []string{"Published order workflow", "order-workflow:1"}},
		},
	})
}

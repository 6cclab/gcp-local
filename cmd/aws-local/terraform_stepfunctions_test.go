package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "stepfunctions", resources: 11,
		imports: []importCheck{
			{"aws_sfn_state_machine.workflow", "arn:aws:states:eu-west-1:000000000000:stateMachine:order-workflow", []string{"order-workflow", "workflow-execution", "orders"}},
			{"aws_sfn_state_machine.bulk", "arn:aws:states:eu-west-1:000000000000:stateMachine:bulk-orders", []string{"bulk-orders", "DISTRIBUTED", "JSONata"}},
			{"aws_sfn_state_machine.totals", "arn:aws:states:eu-west-1:000000000000:stateMachine:order-totals", []string{"order-totals", "JSONata"}},
			{"aws_sfn_activity.review", "arn:aws:states:eu-west-1:000000000000:activity:order-review", []string{"order-review", "orders"}},
			{"aws_sfn_alias.live", "arn:aws:states:eu-west-1:000000000000:stateMachine:order-workflow:live", []string{"Published order workflow", "order-workflow:1"}},
		},
	})
}

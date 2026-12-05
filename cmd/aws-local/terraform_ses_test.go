package main

func init() {
	const topic = "arn:aws:sns:us-east-1:000000000000:email-events"
	awsExamples = append(awsExamples, awsExample{
		dir: "ses", resources: 16,
		// aws_sns_topic_subscription.sms isn't imported: confirmation_timeout_in_minutes
		// and endpoint_auto_confirms live only in Terraform state, so an import
		// can't read them back, against real AWS too.
		imports: []importCheck{
			{"aws_ses_email_identity.sender", "sender@example.test", []string{"sender@example.test"}},
			{"aws_ses_domain_identity.example", "example.test", []string{"example.test", "verification_token"}},
			{"aws_ses_template.welcome", "welcome", []string{"Welcome, {{name}}"}},
			{"aws_ses_configuration_set.outbound", "outbound", []string{"outbound"}},
			{"aws_ses_event_destination.sns", "outbound/sns", []string{topic, "delivery"}},
			{"aws_sesv2_email_identity.sender", "billing@example.test", []string{"billing@example.test", "billing"}},
		},
	})
}

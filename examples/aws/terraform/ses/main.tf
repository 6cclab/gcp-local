terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

resource "aws_ses_email_identity" "sender" {
  email = "sender@example.test"
}

resource "aws_ses_domain_identity" "example" {
  domain = "example.test"
}

resource "aws_ses_template" "welcome" {
  name    = "welcome"
  subject = "Welcome, {{name}}"
  text    = "Hello {{name}}."
  html    = "<p>Hello {{name}}.</p>"
}

resource "aws_ses_configuration_set" "outbound" {
  name = "outbound"
}

resource "aws_sns_topic" "events" {
  name = "email-events"
}

resource "aws_sns_topic_policy" "events" {
  arn = aws_sns_topic.events.arn
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ses.amazonaws.com" }
      Action    = "sns:Publish"
      Resource  = aws_sns_topic.events.arn
    }]
  })
}

resource "aws_ses_event_destination" "sns" {
  name                   = "sns"
  configuration_set_name = aws_ses_configuration_set.outbound.name
  enabled                = true
  matching_types         = ["send", "delivery"]

  sns_destination {
    topic_arn = aws_sns_topic.events.arn
  }

  depends_on = [aws_sns_topic_policy.events]
}

resource "aws_sesv2_email_identity" "sender" {
  email_identity = "billing@example.test"
  tags           = { team = "billing" }
}

resource "aws_sns_topic_subscription" "sms" {
  topic_arn = aws_sns_topic.events.arn
  protocol  = "sms"
  endpoint  = "+12025550100"
}

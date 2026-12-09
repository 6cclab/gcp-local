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

# Receiving mail: aws-local takes mail for verified domains on its SMTP
# listener (`stackyard aws status` shows the port) and runs the active rule set.
resource "aws_s3_bucket" "mail" {
  bucket = "inbound-mail"
}

resource "aws_ses_receipt_rule_set" "inbound" {
  rule_set_name = "inbound"
}

resource "aws_ses_receipt_rule" "store" {
  name          = "store"
  rule_set_name = aws_ses_receipt_rule_set.inbound.rule_set_name
  recipients    = ["inbox@example.test"]
  enabled       = true
  scan_enabled  = true

  add_header_action {
    header_name  = "X-Received-By"
    header_value = "aws-local"
    position     = 1
  }

  s3_action {
    bucket_name       = aws_s3_bucket.mail.bucket
    object_key_prefix = "inbox/"
    position          = 2
  }

  sns_action {
    topic_arn = aws_sns_topic.events.arn
    position  = 3
  }

  depends_on = [aws_sns_topic_policy.events]
}

resource "aws_ses_active_receipt_rule_set" "inbound" {
  rule_set_name = aws_ses_receipt_rule_set.inbound.rule_set_name
  depends_on    = [aws_ses_receipt_rule.store]
}

# Bounces for example.test go to the topic, with the original headers.
resource "aws_ses_identity_notification_topic" "bounce" {
  identity                 = aws_ses_domain_identity.example.domain
  notification_type        = "Bounce"
  topic_arn                = aws_sns_topic.events.arn
  include_original_headers = true
}

resource "aws_sesv2_configuration_set" "transactional" {
  configuration_set_name = "transactional"

  delivery_options {
    tls_policy = "REQUIRE"
  }

  sending_options {
    sending_enabled = true
  }

  suppression_options {
    suppressed_reasons = ["BOUNCE", "COMPLAINT"]
  }
}

resource "aws_sesv2_account_suppression_attributes" "main" {
  suppressed_reasons = ["BOUNCE"]
}

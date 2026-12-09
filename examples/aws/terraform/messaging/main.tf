# Messaging as a team would set it up: an orders queue with a dead-letter
# queue, a FIFO queue for ordered jobs, and an SNS topic that fans events out
# to the orders queue through a filter policy. Run it with
# `stackyard aws terraform apply`.

terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

provider "aws" {
  region = "eu-west-1"
}

data "aws_caller_identity" "me" {}

data "aws_region" "current" {}

# The orders queue's ARN, built from its name: its own policy and the
# dead-letter queue's allow-list both name it, and a queue can't refer to
# itself.
locals {
  orders_queue_arn = "arn:aws:sqs:${data.aws_region.current.region}:${data.aws_caller_identity.me.account_id}:orders"
}

resource "aws_sqs_queue" "orders_dlq" {
  name                      = "orders-dlq"
  message_retention_seconds = 1209600
  # Only the orders queue may use the dead-letter queue.
  redrive_allow_policy = jsonencode({
    redrivePermission = "byQueue"
    sourceQueueArns   = [local.orders_queue_arn]
  })
  tags = {
    team = "platform"
  }
}

resource "aws_sqs_queue" "orders" {
  name                       = "orders"
  visibility_timeout_seconds = 60
  delay_seconds              = 5
  receive_wait_time_seconds  = 10
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.orders_dlq.arn
    maxReceiveCount     = 5
  })
  policy = data.aws_iam_policy_document.orders_queue.json
  tags = {
    team = "platform"
    env  = "dev"
  }
}

resource "aws_sqs_queue" "jobs" {
  name                        = "jobs.fifo"
  fifo_queue                  = true
  content_based_deduplication = true
  tags = {
    team = "platform"
  }
}

resource "aws_sns_topic" "events" {
  name         = "order-events"
  display_name = "Order events"
  tags = {
    team = "platform"
  }
}

data "aws_iam_policy_document" "topic" {
  statement {
    sid       = "AccountPublishes"
    actions   = ["sns:Publish", "sns:Subscribe"]
    resources = [aws_sns_topic.events.arn]
    principals {
      type        = "AWS"
      identifiers = [data.aws_caller_identity.me.account_id]
    }
  }
}

resource "aws_sns_topic_policy" "events" {
  arn    = aws_sns_topic.events.arn
  policy = data.aws_iam_policy_document.topic.json
}

data "aws_iam_policy_document" "orders_queue" {
  statement {
    sid       = "TopicDelivers"
    actions   = ["sqs:SendMessage"]
    resources = [local.orders_queue_arn]
    principals {
      type        = "Service"
      identifiers = ["sns.amazonaws.com"]
    }
    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_sns_topic.events.arn]
    }
  }
}

resource "aws_sns_topic_subscription" "orders" {
  topic_arn            = aws_sns_topic.events.arn
  protocol             = "sqs"
  endpoint             = aws_sqs_queue.orders.arn
  raw_message_delivery = true
  filter_policy = jsonencode({
    kind  = ["order_created", { prefix = "order_" }]
    total = [{ numeric = [">", 0] }]
  })
}

output "orders_queue_url" {
  value = aws_sqs_queue.orders.url
}

output "topic_arn" {
  value = aws_sns_topic.events.arn
}

# SMS settings for the region. The SMS sandbox isn't a Terraform resource:
# turn it on for aws-local with "sandbox": true in its config.
resource "aws_sns_sms_preferences" "main" {
  default_sms_type    = "Transactional"
  default_sender_id   = "Orders"
  monthly_spend_limit = 10
}

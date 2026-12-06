terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = "~> 2.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

resource "aws_scheduler_schedule_group" "demo" {
  name = "scheduler-demo"
  tags = { project = "scheduler" }
}

resource "aws_sqs_queue" "demo" {
  name = "scheduler-demo"
}

resource "aws_iam_role" "scheduler" {
  name = "scheduler-demo-execution"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "scheduler.amazonaws.com" }
      Condition = { ArnEquals = { "aws:SourceArn" = aws_scheduler_schedule_group.demo.arn } }
    }]
  })
}

resource "aws_iam_role_policy" "scheduler" {
  name = "scheduler-demo-targets"
  role = aws_iam_role.scheduler.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = "sqs:SendMessage", Resource = aws_sqs_queue.demo.arn },
      { Effect = "Allow", Action = "lambda:InvokeFunction", Resource = aws_lambda_function.demo.arn },
    ]
  })
}

resource "aws_iam_role" "lambda" {
  name = "scheduler-demo-lambda"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

data "archive_file" "demo" {
  type        = "zip"
  output_path = "${path.module}/demo.zip"
  source {
    filename = "index.py"
    content  = "def handler(event, context):\n    return event\n"
  }
}

resource "aws_lambda_function" "demo" {
  function_name = "scheduler-demo"
  role          = aws_iam_role.lambda.arn
  filename      = data.archive_file.demo.output_path
  code_sha256   = data.archive_file.demo.output_base64sha256
  runtime       = "python3.13"
  handler       = "index.handler"
}

resource "aws_scheduler_schedule" "rate" {
  name                = "rate"
  group_name          = aws_scheduler_schedule_group.demo.name
  schedule_expression = "rate(5 minutes)"

  flexible_time_window {
    mode = "OFF"
  }

  target {
    arn      = aws_sqs_queue.demo.arn
    role_arn = aws_iam_role.scheduler.arn
    input    = jsonencode({ scheduledTime = "<aws.scheduler.scheduled-time>" })
  }

  depends_on = [aws_iam_role_policy.scheduler]
}

resource "aws_scheduler_schedule" "cron" {
  name                         = "cron"
  group_name                   = aws_scheduler_schedule_group.demo.name
  schedule_expression          = "cron(0 9 ? * MON-FRI *)"
  schedule_expression_timezone = "America/New_York"

  flexible_time_window {
    mode                      = "FLEXIBLE"
    maximum_window_in_minutes = 10
  }

  target {
    arn      = aws_lambda_function.demo.arn
    role_arn = aws_iam_role.scheduler.arn
    input    = jsonencode({ run = "weekday" })
  }

  depends_on = [aws_iam_role_policy.scheduler]
}

resource "aws_scheduler_schedule" "universal" {
  name                = "universal"
  group_name          = aws_scheduler_schedule_group.demo.name
  schedule_expression = "rate(1 hour)"

  flexible_time_window {
    mode = "OFF"
  }

  target {
    arn      = "arn:aws:scheduler:::aws-sdk:sqs:sendMessage"
    role_arn = aws_iam_role.scheduler.arn
    input = jsonencode({
      QueueUrl    = aws_sqs_queue.demo.url
      MessageBody = "Sent by the Scheduler universal target"
    })
  }

  depends_on = [aws_iam_role_policy.scheduler]
}

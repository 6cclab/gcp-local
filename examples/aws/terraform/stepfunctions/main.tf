# Run with `aws-local terraform apply`. Start order-workflow:live with an
# input such as {"orders":[{"id":"123"}]} to invoke the worker for each order.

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
  region = "eu-west-1"
}

resource "aws_iam_role" "workflow" {
  name = "workflow-execution"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "states.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role" "worker" {
  name = "process-order-worker"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

data "archive_file" "worker" {
  type        = "zip"
  output_path = "${path.module}/worker.zip"
  source {
    filename = "worker.py"
    content  = "def handler(event, context):\n    return {'order': event, 'processed': True}\n"
  }
}

resource "aws_lambda_function" "worker" {
  function_name = "process-order"
  role          = aws_iam_role.worker.arn
  filename      = data.archive_file.worker.output_path
  code_sha256   = data.archive_file.worker.output_base64sha256
  runtime       = "python3.13"
  handler       = "worker.handler"
}

resource "aws_sfn_state_machine" "workflow" {
  name     = "order-workflow"
  role_arn = aws_iam_role.workflow.arn
  publish  = true

  # The provider does not record the create-time publish flag on import.
  lifecycle {
    ignore_changes = [publish]
  }

  definition = jsonencode({
    StartAt = "CheckOrders"
    States = {
      CheckOrders = {
        Type = "Choice"
        Choices = [{
          Variable  = "$.orders"
          IsPresent = true
          Next      = "Process"
        }]
        Default = "Done"
      }
      Process = {
        Type           = "Map"
        ItemsPath      = "$.orders"
        MaxConcurrency = 4
        ItemProcessor = {
          ProcessorConfig = { Mode = "INLINE" }
          StartAt         = "Invoke"
          States = {
            Invoke = {
              Type     = "Task"
              Resource = "arn:aws:states:::lambda:invoke"
              Parameters = {
                FunctionName = aws_lambda_function.worker.arn
                "Payload.$"  = "$"
              }
              Retry = [{
                ErrorEquals     = ["Lambda.ServiceException"]
                IntervalSeconds = 2
                MaxAttempts     = 2
              }]
              Catch = [{
                ErrorEquals = ["States.ALL"]
                Next        = "RecordFailure"
              }]
              End = true
            }
            RecordFailure = { Type = "Pass", End = true }
          }
        }
        Next = "Done"
      }
      Done = { Type = "Succeed" }
    }
  })

  tags = {
    team = "orders"
  }
}

resource "aws_sfn_activity" "review" {
  name = "order-review"
  tags = {
    team = "orders"
  }
}

resource "aws_sfn_alias" "live" {
  name        = "live"
  description = "Published order workflow"

  routing_configuration {
    state_machine_version_arn = aws_sfn_state_machine.workflow.state_machine_version_arn
    weight                    = 100
  }
}

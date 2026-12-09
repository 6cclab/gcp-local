# A Lambda function with a published alias, S3 permission, logs, and an SQS
# event source. Run it with `stackyard aws terraform apply`.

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

resource "aws_iam_role" "worker" {
  name = "lambda-worker"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "logs" {
  role       = aws_iam_role.worker.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

data "archive_file" "worker" {
  type        = "zip"
  output_path = "${path.module}/worker.zip"
  source {
    filename = "worker.py"
    content  = "def handler(event, context):\n    return event\n"
  }
}

resource "aws_lambda_function" "worker" {
  function_name = "worker"
  role          = aws_iam_role.worker.arn
  filename      = data.archive_file.worker.output_path
  runtime       = "python3.13"
  handler       = "worker.handler"
  code_sha256   = data.archive_file.worker.output_base64sha256
  publish       = true
  timeout       = 10
  memory_size   = 256

  environment {
    variables = { STAGE = "local" }
  }

  tags = { team = "platform" }

  depends_on = [aws_iam_role_policy_attachment.logs, aws_cloudwatch_log_group.worker]

  lifecycle {
    # Lambda imports cannot recover the local archive path or publish setting.
    ignore_changes = [filename, publish]
  }
}

resource "aws_lambda_alias" "live" {
  name             = "live"
  function_name    = aws_lambda_function.worker.function_name
  function_version = aws_lambda_function.worker.version
}

resource "aws_lambda_permission" "uploads" {
  statement_id  = "AllowS3Uploads"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.worker.function_name
  principal     = "s3.amazonaws.com"
  source_arn    = "arn:aws:s3:::worker-uploads"
}

resource "aws_cloudwatch_log_group" "worker" {
  name              = "/aws/lambda/worker"
  retention_in_days = 7
}

resource "aws_sqs_queue" "worker" {
  name = "lambda-worker"
}

resource "aws_lambda_event_source_mapping" "worker" {
  event_source_arn = aws_sqs_queue.worker.arn
  function_name    = aws_lambda_function.worker.arn
  batch_size       = 10
}

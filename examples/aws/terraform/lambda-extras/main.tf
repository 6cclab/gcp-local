# Apply with stackyard aws terraform apply. Use the outputs to call the function.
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

resource "aws_iam_role" "function" {
  name = "lambda-extras"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

data "archive_file" "layer" {
  type        = "zip"
  output_path = "${path.module}/layer.zip"
  source {
    filename = "python/greeting.py"
    content  = "MESSAGE = 'hello from a layer'\n"
  }
}

resource "aws_lambda_layer_version" "greeting" {
  layer_name          = "lambda-extras-greeting"
  filename            = data.archive_file.layer.output_path
  compatible_runtimes = ["python3.13"]
  description         = "Greeting module"

  lifecycle {
    # Lambda imports cannot recover the local archive path.
    ignore_changes = [filename]
  }
}

data "archive_file" "function" {
  type        = "zip"
  output_path = "${path.module}/function.zip"
  source {
    filename = "main.py"
    content  = <<-PYTHON
      from greeting import MESSAGE

      def handler(event, context):
          return {"message": MESSAGE, "path": event["rawPath"]}
    PYTHON
  }
}

resource "aws_lambda_function" "greeting" {
  function_name = "lambda-extras-greeting"
  role          = aws_iam_role.function.arn
  filename      = data.archive_file.function.output_path
  code_sha256   = data.archive_file.function.output_base64sha256
  runtime       = "python3.13"
  handler       = "main.handler"
  layers        = [aws_lambda_layer_version.greeting.arn]
  publish       = true
}

resource "aws_lambda_alias" "live" {
  name             = "live"
  function_name    = aws_lambda_function.greeting.function_name
  function_version = aws_lambda_function.greeting.version
}

resource "aws_lambda_function_url" "latest" {
  function_name      = aws_lambda_function.greeting.function_name
  authorization_type = "NONE"

  cors {
    allow_origins = ["https://example.com"]
    allow_methods = ["GET"]
  }
}

resource "aws_lambda_function_url" "live" {
  function_name      = aws_lambda_function.greeting.function_name
  qualifier          = aws_lambda_alias.live.name
  authorization_type = "AWS_IAM"
}

output "function_url" {
  value = aws_lambda_function_url.latest.function_url
}

output "alias_url" {
  value = aws_lambda_function_url.live.function_url
}

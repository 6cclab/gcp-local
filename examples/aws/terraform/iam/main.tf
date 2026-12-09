# IAM as a team would set it up: a role for a service with managed and
# inline policies, a CI user with a key in a group, an instance profile and a
# GitHub Actions OIDC provider. Run it with `stackyard aws terraform apply`.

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

data "aws_iam_policy_document" "lambda_trust" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

data "aws_iam_policy_document" "read_assets" {
  statement {
    actions   = ["s3:GetObject", "s3:ListBucket"]
    resources = ["arn:aws:s3:::assets", "arn:aws:s3:::assets/*"]
  }
}

resource "aws_iam_role" "app" {
  name                 = "app"
  path                 = "/services/"
  description          = "Runs the app"
  assume_role_policy   = data.aws_iam_policy_document.lambda_trust.json
  max_session_duration = 7200
  tags = {
    team = "platform"
  }
}

resource "aws_iam_policy" "read_assets" {
  name        = "read-assets"
  description = "Read the assets bucket"
  policy      = data.aws_iam_policy_document.read_assets.json
}

resource "aws_iam_role_policy_attachment" "app_assets" {
  role       = aws_iam_role.app.name
  policy_arn = aws_iam_policy.read_assets.arn
}

resource "aws_iam_role_policy_attachment" "app_logs" {
  role       = aws_iam_role.app.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

resource "aws_iam_role_policy" "app_queue" {
  name = "send-to-queue"
  role = aws_iam_role.app.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["sqs:SendMessage"]
      Resource = "*"
    }]
  })
}

resource "aws_iam_group" "deployers" {
  name = "deployers"
}

resource "aws_iam_user" "ci" {
  name = "ci"
  tags = {
    purpose = "deploys"
  }
}

resource "aws_iam_user_group_membership" "ci" {
  user   = aws_iam_user.ci.name
  groups = [aws_iam_group.deployers.name]
}

resource "aws_iam_group_policy_attachment" "deployers_assets" {
  group      = aws_iam_group.deployers.name
  policy_arn = aws_iam_policy.read_assets.arn
}

resource "aws_iam_access_key" "ci" {
  user = aws_iam_user.ci.name
}

resource "aws_iam_instance_profile" "web" {
  name = "web"
  role = aws_iam_role.app.name
}

resource "aws_iam_openid_connect_provider" "github" {
  url             = "https://token.actions.githubusercontent.com"
  client_id_list  = ["sts.amazonaws.com"]
  thumbprint_list = ["6938fd4d98bab03faadb97b34396831e3780aea1"]
}

output "account_id" {
  value = data.aws_caller_identity.me.account_id
}

output "role_arn" {
  value = aws_iam_role.app.arn
}

output "ci_key_id" {
  value = aws_iam_access_key.ci.id
}

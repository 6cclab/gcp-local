# Secrets as a team would keep them: a customer-managed KMS key with rotation
# and a key policy, a secret and a SecureString parameter encrypted with it,
# plain parameters for config, and data sources that read the values back.
# Run it with `aws-local terraform apply`.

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

locals {
  account_root = "arn:aws:iam::${data.aws_caller_identity.me.account_id}:root"
}

data "aws_iam_policy_document" "key" {
  statement {
    sid       = "Enable IAM User Permissions"
    actions   = ["kms:*"]
    resources = ["*"]
    principals {
      type        = "AWS"
      identifiers = [local.account_root]
    }
  }
}

resource "aws_kms_key" "app" {
  description             = "Encrypts the app's secrets"
  enable_key_rotation     = true
  rotation_period_in_days = 180
  deletion_window_in_days = 7
  policy                  = data.aws_iam_policy_document.key.json

  tags = {
    app = "billing"
  }

  # Only the create call takes these, and AWS doesn't return them, so a key
  # that's been imported would plan an update for them otherwise.
  lifecycle {
    ignore_changes = [bypass_policy_lockout_safety_check, deletion_window_in_days]
  }
}

resource "aws_kms_alias" "app" {
  name          = "alias/app-secrets"
  target_key_id = aws_kms_key.app.key_id
}

resource "aws_secretsmanager_secret" "db" {
  name                    = "app/db-password"
  description             = "Database credentials for the billing app"
  kms_key_id              = aws_kms_key.app.arn
  recovery_window_in_days = 0

  tags = {
    app = "billing"
    env = "dev"
  }

  # Only the delete and create calls take these, and AWS doesn't return
  # them, so an imported secret would plan an update for them otherwise.
  lifecycle {
    ignore_changes = [recovery_window_in_days, force_overwrite_replica_secret]
  }
}

resource "aws_secretsmanager_secret_version" "db" {
  secret_id = aws_secretsmanager_secret.db.id
  secret_string = jsonencode({
    username = "billing"
    password = "correct-horse-battery-staple"
  })
}

data "aws_iam_policy_document" "secret" {
  statement {
    sid       = "AccountReadsTheSecret"
    actions   = ["secretsmanager:GetSecretValue"]
    resources = ["*"]
    principals {
      type        = "AWS"
      identifiers = [local.account_root]
    }
  }
}

resource "aws_secretsmanager_secret_policy" "db" {
  secret_arn = aws_secretsmanager_secret.db.arn
  policy     = data.aws_iam_policy_document.secret.json
}

resource "aws_ssm_parameter" "region" {
  name        = "/billing/region"
  description = "Region the billing app runs in"
  type        = "String"
  value       = "eu-west-1"

  tags = {
    app = "billing"
  }
}

resource "aws_ssm_parameter" "hosts" {
  name  = "/billing/allowed-hosts"
  type  = "StringList"
  value = "billing.example.com,billing.internal"
}

resource "aws_ssm_parameter" "api_key" {
  name        = "/billing/api-key"
  description = "Key for the payments provider"
  type        = "SecureString"
  key_id      = aws_kms_key.app.arn
  value       = "pk_live_0123456789"
}

data "aws_secretsmanager_secret_version" "db" {
  secret_id  = aws_secretsmanager_secret.db.id
  depends_on = [aws_secretsmanager_secret_version.db]
}

data "aws_ssm_parameter" "api_key" {
  name            = aws_ssm_parameter.api_key.name
  with_decryption = true
}

output "db_username" {
  value     = jsondecode(data.aws_secretsmanager_secret_version.db.secret_string)["username"]
  sensitive = true
}

output "api_key_matches" {
  value     = data.aws_ssm_parameter.api_key.value == aws_ssm_parameter.api_key.value
  sensitive = true
}

output "key_id" {
  value = aws_kms_key.app.key_id
}

output "secret_arn" {
  value = aws_secretsmanager_secret.db.arn
}

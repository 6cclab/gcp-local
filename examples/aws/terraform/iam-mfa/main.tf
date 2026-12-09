# A user and a virtual MFA device for them. Terraform can create the device and
# read its seed, but enabling it takes two codes from an authenticator app
# (`aws iam enable-mfa-device`), so that step stays outside the config.
# Run it with `stackyard aws terraform apply`.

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

resource "aws_iam_user" "operator" {
  name = "operator"
}

resource "aws_iam_virtual_mfa_device" "operator" {
  virtual_mfa_device_name = "operator-phone"
  path                    = "/people/"
  tags                    = { owner = "operator" }
}

# Anything this user does needs a session from `aws sts get-session-token`
# with the device's code.
resource "aws_iam_user_policy" "operator_needs_mfa" {
  name = "require-mfa"
  user = aws_iam_user.operator.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Deny"
      Action    = "*"
      Resource  = "*"
      Condition = { BoolIfExists = { "aws:MultiFactorAuthPresent" = "false" } }
    }]
  })
}

output "mfa_serial_number" {
  value = aws_iam_virtual_mfa_device.operator.arn
}

output "mfa_seed" {
  value     = aws_iam_virtual_mfa_device.operator.base_32_string_seed
  sensitive = true
}

terraform {
  required_providers {
    aws = {
      source = "hashicorp/aws"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

resource "aws_organizations_organization" "local" {
  feature_set          = "ALL"
  enabled_policy_types = ["SERVICE_CONTROL_POLICY", "TAG_POLICY"]
}

resource "aws_organizations_organizational_unit" "workloads" {
  name      = "Workloads"
  parent_id = aws_organizations_organization.local.roots[0].id
  tags      = { team = "platform" }
}

resource "aws_organizations_organizational_unit" "development" {
  name      = "Development"
  parent_id = aws_organizations_organizational_unit.workloads.id
}

resource "aws_organizations_account" "development" {
  name      = "Development"
  email     = "development@example.test"
  parent_id = aws_organizations_organizational_unit.development.id
}

resource "aws_organizations_policy" "protect_buckets" {
  name = "ProtectBuckets"
  type = "SERVICE_CONTROL_POLICY"
  content = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Deny"
      Action   = "s3:DeleteBucket"
      Resource = "*"
    }]
  })
  depends_on = [aws_organizations_organization.local]
}

resource "aws_organizations_policy_attachment" "protect_buckets" {
  policy_id = aws_organizations_policy.protect_buckets.id
  target_id = aws_organizations_organizational_unit.workloads.id
}

resource "aws_organizations_policy" "team_tags" {
  name = "TeamTags"
  type = "TAG_POLICY"
  content = jsonencode({
    tags = {
      team = {
        tag_key   = { "@@assign" = "team" }
        tag_value = { "@@assign" = ["platform", "development"] }
      }
    }
  })
  depends_on = [aws_organizations_organization.local]
}

resource "aws_organizations_policy_attachment" "team_tags" {
  policy_id = aws_organizations_policy.team_tags.id
  target_id = aws_organizations_organizational_unit.workloads.id
}

output "organization_id" {
  value = aws_organizations_organization.local.id
}

output "development_ou_id" {
  value = aws_organizations_organizational_unit.development.id
}

output "development_account_id" {
  value = aws_organizations_account.development.id
}

output "protect_buckets_id" {
  value = aws_organizations_policy.protect_buckets.id
}

output "protect_buckets_attachment_id" {
  value = "${aws_organizations_organizational_unit.workloads.id}:${aws_organizations_policy.protect_buckets.id}"
}

data "aws_ssoadmin_instances" "local" {
  depends_on = [aws_organizations_organization.local]
}

locals {
  instance_arn     = one(data.aws_ssoadmin_instances.local.arns)
  identity_store   = one(data.aws_ssoadmin_instances.local.identity_store_ids)
  admin_policy_arn = "arn:aws:iam::aws:policy/AdministratorAccess"
}

resource "aws_identitystore_user" "developer" {
  identity_store_id = local.identity_store
  user_name         = "developer"
  display_name      = "Local Developer"
  name {
    given_name  = "Local"
    family_name = "Developer"
  }
}

resource "aws_ssoadmin_permission_set" "developer" {
  instance_arn     = local.instance_arn
  name             = "Developer"
  description      = "Local development access"
  session_duration = "PT1H"
}

resource "aws_ssoadmin_managed_policy_attachment" "developer" {
  instance_arn       = local.instance_arn
  managed_policy_arn = local.admin_policy_arn
  permission_set_arn = aws_ssoadmin_permission_set.developer.arn
}

resource "aws_ssoadmin_account_assignment" "developer" {
  instance_arn       = local.instance_arn
  permission_set_arn = aws_ssoadmin_permission_set.developer.arn
  principal_id       = aws_identitystore_user.developer.user_id
  principal_type     = "USER"
  target_id          = aws_organizations_account.development.id
  target_type        = "AWS_ACCOUNT"

  depends_on = [aws_ssoadmin_managed_policy_attachment.developer]
}

output "permission_set_id" {
  value = "${aws_ssoadmin_permission_set.developer.arn},${local.instance_arn}"
}

output "assignment_id" {
  value = join(",", [
    aws_identitystore_user.developer.user_id,
    "USER",
    aws_organizations_account.development.id,
    "AWS_ACCOUNT",
    aws_ssoadmin_permission_set.developer.arn,
    local.instance_arn,
  ])
}

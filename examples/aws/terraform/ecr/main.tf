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

resource "aws_ecr_repository" "app" {
  name                 = "team/app"
  force_delete         = true
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }

  encryption_configuration {
    encryption_type = "AES256"
  }

  # The provider uses force_delete only when it deletes a repository. It
  # cannot recover this setting from ECR when importing a repository.
  lifecycle {
    ignore_changes = [force_delete]
  }

  tags = {
    Team = "platform"
  }
}

resource "aws_ecr_lifecycle_policy" "app" {
  repository = aws_ecr_repository.app.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the ten most recent images"
      selection = {
        tagStatus   = "any"
        countType   = "imageCountMoreThan"
        countNumber = 10
      }
      action = { type = "expire" }
    }]
  })
}

resource "aws_ecr_repository_policy" "app" {
  repository = aws_ecr_repository.app.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "Pull"
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::000000000000:root" }
      Action    = ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
    }]
  })
}

# Images pushed to team/* repositories are copied to us-west-2. The copy's
# repository is made from the creation template below.
resource "aws_ecr_replication_configuration" "team" {
  replication_configuration {
    rule {
      destination {
        region      = "us-west-2"
        registry_id = "000000000000"
      }

      repository_filter {
        filter      = "team"
        filter_type = "PREFIX_MATCH"
      }
    }
  }
}

# Settings for repositories ECR makes itself: the repositories of the pull
# through cache rule below, and replicas under mirror/.
resource "aws_ecr_repository_creation_template" "mirror" {
  prefix               = "mirror"
  description          = "Pull through cache repositories"
  applied_for          = ["PULL_THROUGH_CACHE", "REPLICATION"]
  image_tag_mutability = "MUTABLE"

  encryption_configuration {
    encryption_type = "AES256"
  }

  resource_tags = {
    Team = "platform"
  }
}

resource "aws_ecr_pull_through_cache_rule" "ecr_public" {
  ecr_repository_prefix = "mirror"
  upstream_registry_url = "public.ecr.aws"
}

data "aws_ecr_authorization_token" "local" {}

output "repository_uri" {
  value = aws_ecr_repository.app.repository_url
}

output "proxy_endpoint" {
  value = data.aws_ecr_authorization_token.local.proxy_endpoint
}

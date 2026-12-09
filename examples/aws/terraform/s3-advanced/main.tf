# S3's newer features: Intelligent-Tiering archive tiers, an Express One Zone
# directory bucket, a Multi-Region Access Point over buckets in two Regions, an
# Object Lambda access point, and an S3 Tables table bucket with a namespace
# and a table. Run it with `stackyard aws terraform apply`.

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

data "aws_caller_identity" "current" {}

# Intelligent-Tiering: logs move to Archive Access after 90 days without a read.
resource "aws_s3_bucket" "archive" {
  bucket = "acme-archive"
}

resource "aws_s3_bucket_intelligent_tiering_configuration" "logs" {
  bucket = aws_s3_bucket.archive.id
  name   = "cold-logs"
  status = "Enabled"

  filter {
    prefix = "logs/"
  }

  tiering {
    access_tier = "ARCHIVE_ACCESS"
    days        = 90
  }

  tiering {
    access_tier = "DEEP_ARCHIVE_ACCESS"
    days        = 180
  }
}

# Express One Zone: one Availability Zone, session credentials.
resource "aws_s3_directory_bucket" "scratch" {
  bucket = "acme-scratch--euw1-az1--x-s3"

  location {
    name = "euw1-az1"
  }
}

# A Multi-Region Access Point over a bucket in each of two Regions.
resource "aws_s3_bucket" "primary" {
  bucket = "acme-global-eu"
}

resource "aws_s3_bucket" "secondary" {
  bucket = "acme-global-us"
  region = "us-west-2"
}

resource "aws_s3control_multi_region_access_point" "global" {
  details {
    name = "acme-global"

    region {
      bucket = aws_s3_bucket.primary.id
    }

    region {
      bucket = aws_s3_bucket.secondary.id
    }
  }
}

# An Object Lambda access point: reads through it run a function first.
resource "aws_s3_bucket" "documents" {
  bucket = "acme-documents"
}

resource "aws_s3_access_point" "documents" {
  bucket = aws_s3_bucket.documents.id
  name   = "acme-documents-ap"
}

resource "aws_s3control_object_lambda_access_point" "redact" {
  name = "acme-redact"

  configuration {
    supporting_access_point = aws_s3_access_point.documents.arn

    transformation_configuration {
      actions = ["GetObject"]

      content_transformation {
        aws_lambda {
          function_arn = "arn:aws:lambda:eu-west-1:${data.aws_caller_identity.current.account_id}:function:redact"
        }
      }
    }
  }
}

# S3 Tables: a table bucket, a namespace, and an Iceberg table.
resource "aws_s3tables_table_bucket" "lake" {
  name = "acme-lake"
}

resource "aws_s3tables_namespace" "sales" {
  namespace        = "sales"
  table_bucket_arn = aws_s3tables_table_bucket.lake.arn
}

resource "aws_s3tables_table" "orders" {
  name             = "orders"
  namespace        = aws_s3tables_namespace.sales.namespace
  table_bucket_arn = aws_s3tables_namespace.sales.table_bucket_arn
  format           = "ICEBERG"
}

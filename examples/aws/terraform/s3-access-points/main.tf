# An S3 access point that only a VPC reaches: the access point takes requests
# through a VPC endpoint in its VPC, the endpoint's policy lets only that access
# point through, and the bucket hands its access control to access points of
# this account. Run it with `stackyard aws terraform apply`.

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

resource "aws_vpc" "data" {
  cidr_block = "10.50.0.0/16"
  tags       = { Name = "data" }
}

resource "aws_s3_bucket" "records" {
  bucket = "acme-records"
}

resource "aws_s3_access_point" "internal" {
  bucket = aws_s3_bucket.records.id
  name   = "acme-records-internal"

  vpc_configuration {
    vpc_id = aws_vpc.data.id
  }
}

resource "aws_vpc_endpoint" "s3" {
  vpc_id            = aws_vpc.data.id
  service_name      = "com.amazonaws.eu-west-1.s3"
  vpc_endpoint_type = "Interface"

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = "*"
      Action    = ["s3:GetObject", "s3:ListBucket"]
      Resource = [
        aws_s3_access_point.internal.arn,
        "${aws_s3_access_point.internal.arn}/object/*",
      ]
    }]
  })
}

resource "aws_s3control_access_point_policy" "internal" {
  access_point_arn = aws_s3_access_point.internal.arn
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = data.aws_caller_identity.current.account_id }
      Action    = ["s3:GetObject", "s3:ListBucket"]
      Resource = [
        aws_s3_access_point.internal.arn,
        "${aws_s3_access_point.internal.arn}/object/*",
      ]
      Condition = {
        StringEquals = { "aws:SourceVpce" = aws_vpc_endpoint.s3.id }
      }
    }]
  })
}

resource "aws_s3_bucket_policy" "records" {
  bucket = aws_s3_bucket.records.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = "*"
      Action    = ["s3:GetObject", "s3:ListBucket"]
      Resource  = [aws_s3_bucket.records.arn, "${aws_s3_bucket.records.arn}/*"]
      Condition = {
        StringEquals = { "s3:DataAccessPointAccount" = data.aws_caller_identity.current.account_id }
      }
    }]
  })
}

output "access_point_alias" {
  value = aws_s3_access_point.internal.alias
}

output "endpoint_id" {
  value = aws_vpc_endpoint.s3.id
}

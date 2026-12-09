# A provisioned, encrypted stream with a registered consumer and a separate
# on-demand stream. Run it with `stackyard aws terraform apply`.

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

resource "aws_kms_key" "records" {
  description = "Kinesis record encryption"
}

resource "aws_kinesis_stream" "provisioned" {
  name                = "acme-records"
  shard_count         = 2
  retention_period    = 48
  encryption_type     = "KMS"
  kms_key_id          = aws_kms_key.records.arn
  shard_level_metrics = ["IncomingBytes", "OutgoingRecords"]

  tags = {
    team = "platform"
  }
}

resource "aws_kinesis_stream" "on_demand" {
  name = "acme-events"

  stream_mode_details {
    stream_mode = "ON_DEMAND"
  }
}

resource "aws_kinesis_stream_consumer" "reader" {
  name       = "acme-reader"
  stream_arn = aws_kinesis_stream.provisioned.arn
}

resource "aws_kinesis_resource_policy" "provisioned" {
  resource_arn = aws_kinesis_stream.provisioned.arn
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::123456789012:root" }
      Action    = ["kinesis:DescribeStreamSummary", "kinesis:GetRecords", "kinesis:GetShardIterator", "kinesis:ListShards"]
      Resource  = aws_kinesis_stream.provisioned.arn
    }]
  })
}

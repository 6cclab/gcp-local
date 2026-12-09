# An event pipeline as a team would set it up: orders go on their own event
# bus, a rule sends them through an input transformer to a Firehose stream
# that archives them to S3, a nightly schedule rule pings the same stream,
# and the app logs to a CloudWatch log group with a metric filter on errors.
# Run it with `stackyard aws terraform apply`.
#
# The bucket is named by a literal ARN: the stream is created without it.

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

# --- CloudWatch Logs ---

resource "aws_cloudwatch_log_group" "app" {
  name              = "/app/web"
  retention_in_days = 14
  tags = {
    team = "platform"
  }
}

resource "aws_cloudwatch_log_stream" "web" {
  name           = "web-1"
  log_group_name = aws_cloudwatch_log_group.app.name
}

resource "aws_cloudwatch_log_metric_filter" "errors" {
  name           = "app-errors"
  log_group_name = aws_cloudwatch_log_group.app.name
  pattern        = "{ $.level = \"error\" }"

  metric_transformation {
    name          = "AppErrors"
    namespace     = "App"
    value         = "1"
    default_value = "0"
  }
}

# --- IAM roles for the stream and the rule target ---

resource "aws_iam_role" "firehose" {
  name = "archive-firehose"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "firehose.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "firehose_to_s3" {
  name = "write-archive"
  role = aws_iam_role.firehose.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["s3:PutObject", "s3:AbortMultipartUpload", "s3:GetBucketLocation"]
      Resource = ["arn:aws:s3:::events-archive", "arn:aws:s3:::events-archive/*"]
    }]
  })
}

resource "aws_iam_role" "events_to_firehose" {
  name = "events-to-firehose"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "events.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "events_to_firehose" {
  name = "put-records"
  role = aws_iam_role.events_to_firehose.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["firehose:PutRecord", "firehose:PutRecordBatch"]
      Resource = aws_kinesis_firehose_delivery_stream.archive.arn
    }]
  })
}

# --- Firehose ---

resource "aws_kinesis_firehose_delivery_stream" "archive" {
  name        = "orders-archive"
  destination = "extended_s3"

  extended_s3_configuration {
    role_arn           = aws_iam_role.firehose.arn
    bucket_arn         = "arn:aws:s3:::events-archive"
    prefix             = "orders/"
    buffering_size     = 10
    buffering_interval = 120
    compression_format = "GZIP"
  }

  tags = {
    team = "platform"
  }
}

resource "aws_kms_key" "firehose" {
  description = "Firehose stream encryption"
}

# Records are split by the customer in each JSON record, converted to Parquet
# and delivered under one S3 prefix per customer. aws-local has no Glue, so it
# infers the Parquet columns from the records.
resource "aws_kinesis_firehose_delivery_stream" "partitioned" {
  name        = "orders-by-customer"
  destination = "extended_s3"

  server_side_encryption {
    enabled  = true
    key_type = "CUSTOMER_MANAGED_CMK"
    key_arn  = aws_kms_key.firehose.arn
  }

  extended_s3_configuration {
    role_arn            = aws_iam_role.firehose.arn
    bucket_arn          = "arn:aws:s3:::events-archive"
    prefix              = "customers/!{partitionKeyFromQuery:customer}/!{timestamp:yyyy-MM-dd}/"
    error_output_prefix = "errors/!{firehose:error-output-type}/"
    buffering_size      = 64
    buffering_interval  = 120

    dynamic_partitioning_configuration {
      enabled = true
    }

    processing_configuration {
      enabled = true

      processors {
        type = "MetadataExtraction"
        parameters {
          parameter_name  = "JsonParsingEngine"
          parameter_value = "JQ-1.6"
        }
        parameters {
          parameter_name  = "MetadataExtractionQuery"
          parameter_value = "{customer: .customer_id}"
        }
      }

      processors {
        type = "AppendDelimiterToRecord"
        parameters {
          parameter_name  = "Delimiter"
          parameter_value = "\\n"
        }
      }
    }

    data_format_conversion_configuration {
      input_format_configuration {
        deserializer {
          open_x_json_ser_de {}
        }
      }

      output_format_configuration {
        serializer {
          parquet_ser_de {
            compression = "SNAPPY"
          }
        }
      }

      schema_configuration {
        database_name = "orders"
        table_name    = "events"
        role_arn      = aws_iam_role.firehose.arn
      }
    }
  }
}

# --- EventBridge ---

resource "aws_cloudwatch_event_bus" "orders" {
  name = "orders"
  tags = {
    team = "platform"
  }
}

resource "aws_cloudwatch_event_rule" "order_placed" {
  name           = "order-placed"
  description    = "Orders worth archiving"
  event_bus_name = aws_cloudwatch_event_bus.orders.name
  event_pattern = jsonencode({
    source        = ["shop"]
    "detail-type" = ["order placed"]
    detail = {
      total = [{ numeric = [">", 0] }]
    }
  })
  tags = {
    team = "platform"
  }
}

resource "aws_cloudwatch_event_target" "archive_orders" {
  rule           = aws_cloudwatch_event_rule.order_placed.name
  event_bus_name = aws_cloudwatch_event_bus.orders.name
  target_id      = "archive"
  arn            = aws_kinesis_firehose_delivery_stream.archive.arn
  role_arn       = aws_iam_role.events_to_firehose.arn

  input_transformer {
    input_paths = {
      id    = "$.detail.id"
      total = "$.detail.total"
      when  = "$.time"
    }
    input_template = "{\"order\":\"<id>\",\"total\":<total>,\"at\":\"<when>\"}\n"
  }
}

resource "aws_cloudwatch_event_rule" "nightly" {
  name                = "nightly-ping"
  description         = "Marks the start of the nightly batch"
  schedule_expression = "cron(0 2 * * ? *)"
}

resource "aws_cloudwatch_event_target" "nightly_ping" {
  rule      = aws_cloudwatch_event_rule.nightly.name
  target_id = "archive"
  arn       = aws_kinesis_firehose_delivery_stream.archive.arn
  role_arn  = aws_iam_role.events_to_firehose.arn
  input     = jsonencode({ ping = "nightly" })
}

output "bus_arn" {
  value = aws_cloudwatch_event_bus.orders.arn
}

output "stream_arn" {
  value = aws_kinesis_firehose_delivery_stream.archive.arn
}

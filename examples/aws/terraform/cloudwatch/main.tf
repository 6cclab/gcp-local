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

resource "aws_sns_topic" "alerts" {
  name = "cloudwatch-alerts"
}

resource "aws_cloudwatch_log_group" "app" {
  name = "/aws/lambda/cloudwatch-example"
}

resource "aws_cloudwatch_log_metric_filter" "failed" {
  name           = "cloudwatch-failures"
  log_group_name = aws_cloudwatch_log_group.app.name
  pattern        = "ERROR"

  metric_transformation {
    name          = "Failures"
    namespace     = "CloudWatchExample"
    value         = "1"
    default_value = 0
    unit          = "Count"
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "cloudwatch-lambda-errors"
  alarm_description   = "Lambda returned an error."
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  threshold           = 1
  namespace           = "AWS/Lambda"
  metric_name         = "Errors"
  period              = 60
  statistic           = "Sum"
  treat_missing_data  = "notBreaching"
  alarm_actions       = [aws_sns_topic.alerts.arn]

  dimensions = {
    FunctionName = "cloudwatch-example"
  }

  tags = { Environment = "local" }
}

resource "aws_cloudwatch_metric_alarm" "math" {
  alarm_name          = "cloudwatch-total-failures"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  threshold           = 2
  treat_missing_data  = "notBreaching"

  metric_query {
    id          = "failures"
    return_data = false

    metric {
      namespace   = aws_cloudwatch_log_metric_filter.failed.metric_transformation[0].namespace
      metric_name = aws_cloudwatch_log_metric_filter.failed.metric_transformation[0].name
      period      = 60
      stat        = "Sum"
    }
  }

  metric_query {
    id          = "total"
    expression  = "FILL(failures, 0)"
    return_data = true
  }
}

resource "aws_cloudwatch_composite_alarm" "app" {
  alarm_name    = "cloudwatch-app-unhealthy"
  alarm_actions = [aws_sns_topic.alerts.arn]
  actions_suppressor {
    alarm            = aws_cloudwatch_metric_alarm.lambda_errors.arn
    wait_period      = 60
    extension_period = 60
  }

  alarm_rule = "ALARM(\"${aws_cloudwatch_metric_alarm.lambda_errors.alarm_name}\") OR ALARM(\"${aws_cloudwatch_metric_alarm.math.alarm_name}\")"
}

resource "aws_cloudwatch_dashboard" "app" {
  dashboard_name = "cloudwatch-example"
  dashboard_body = jsonencode({
    widgets = [{
      type   = "metric"
      width  = 12
      height = 6
      properties = {
        region = "us-east-1"
        title  = "Lambda errors"
        stat   = "Sum"
        period = 60
        metrics = [
          ["AWS/Lambda", "Errors", "FunctionName", "cloudwatch-example"]
        ]
      }
    }]
  })
}

resource "aws_s3_bucket" "metrics" {
  bucket = "cloudwatch-example-metrics"
}

resource "aws_iam_role" "delivery" {
  name = "cloudwatch-example-delivery"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "firehose.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "delivery" {
  role = aws_iam_role.delivery.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["s3:PutObject", "s3:GetBucketLocation", "s3:ListBucket"]
      Resource = [aws_s3_bucket.metrics.arn, "${aws_s3_bucket.metrics.arn}/*"]
    }]
  })
}

resource "aws_kinesis_firehose_delivery_stream" "metrics" {
  name        = "cloudwatch-example-metrics"
  destination = "extended_s3"

  extended_s3_configuration {
    role_arn           = aws_iam_role.delivery.arn
    bucket_arn         = aws_s3_bucket.metrics.arn
    buffering_interval = 60
  }

  depends_on = [aws_iam_role_policy.delivery]
}

resource "aws_iam_role" "stream" {
  name = "cloudwatch-example-stream"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "streams.metrics.cloudwatch.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "stream" {
  role = aws_iam_role.stream.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["firehose:PutRecord", "firehose:PutRecordBatch"]
      Resource = aws_kinesis_firehose_delivery_stream.metrics.arn
    }]
  })
}

resource "aws_cloudwatch_metric_stream" "example" {
  name          = "cloudwatch-example"
  role_arn      = aws_iam_role.stream.arn
  firehose_arn  = aws_kinesis_firehose_delivery_stream.metrics.arn
  output_format = "json"

  include_filter {
    namespace    = "CloudWatchExample"
    metric_names = ["Failures"]
  }

  depends_on = [aws_iam_role_policy.stream]
}

resource "aws_cloudwatch_contributor_insight_rule" "example" {
  rule_name  = "cloudwatch-example"
  rule_state = "ENABLED"
  rule_definition = jsonencode({
    Schema        = { Name = "CloudWatchLogRule", Version = 1 }
    LogGroupNames = [aws_cloudwatch_log_group.app.name]
    LogFormat     = "JSON"
    Contribution  = { Keys = ["$.error"] }
    AggregateOn   = "Count"
  })
}

# The AWS Terraform provider exposes the band alarm directly. CloudFormation
# supplies the explicit detector and its lifecycle.
resource "aws_cloudformation_stack" "detector" {
  name = "cloudwatch-example-detector"
  template_body = jsonencode({
    Resources = {
      Detector = {
        Type = "AWS::CloudWatch::AnomalyDetector"
        Properties = {
          Namespace  = "CloudWatchExample"
          MetricName = "Failures"
          Stat       = "Sum"
        }
      }
    }
  })
}

resource "aws_cloudwatch_metric_alarm" "anomaly" {
  alarm_name          = "cloudwatch-example-anomaly"
  comparison_operator = "LessThanLowerOrGreaterThanUpperThreshold"
  evaluation_periods  = 1
  threshold_metric_id = "band"

  metric_query {
    id          = "failures"
    return_data = true

    metric {
      namespace   = "CloudWatchExample"
      metric_name = "Failures"
      period      = 60
      stat        = "Sum"
    }
  }

  metric_query {
    id          = "band"
    expression  = "ANOMALY_DETECTION_BAND(failures, 2)"
    return_data = true
  }

  depends_on = [aws_cloudformation_stack.detector]
}

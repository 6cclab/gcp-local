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
  alarm_rule    = "ALARM(\"${aws_cloudwatch_metric_alarm.lambda_errors.alarm_name}\") OR ALARM(\"${aws_cloudwatch_metric_alarm.math.alarm_name}\")"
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

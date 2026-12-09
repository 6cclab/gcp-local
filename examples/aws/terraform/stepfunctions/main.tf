# Run with `stackyard aws terraform apply`. Start order-workflow:live with an
# input such as {"orders":[{"id":"123"}]} to invoke the worker for each order.
#
# order-totals uses the JSONata query language. Start it with
# {"orders":[{"price":40},{"price":75}]}. bulk-orders is a distributed Map over
# the CSV in the order-batches bucket; it writes its results under results/.

terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = "~> 2.0"
    }
  }
}

provider "aws" {
  region = "eu-west-1"
}

resource "aws_iam_role" "workflow" {
  name = "workflow-execution"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "states.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role" "worker" {
  name = "process-order-worker"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

data "archive_file" "worker" {
  type        = "zip"
  output_path = "${path.module}/worker.zip"
  source {
    filename = "worker.py"
    content  = "def handler(event, context):\n    return {'order': event, 'processed': True}\n"
  }
}

resource "aws_lambda_function" "worker" {
  function_name = "process-order"
  role          = aws_iam_role.worker.arn
  filename      = data.archive_file.worker.output_path
  code_sha256   = data.archive_file.worker.output_base64sha256
  runtime       = "python3.13"
  handler       = "worker.handler"
}

resource "aws_sfn_state_machine" "workflow" {
  name     = "order-workflow"
  role_arn = aws_iam_role.workflow.arn
  publish  = true

  # The provider does not record the create-time publish flag on import.
  lifecycle {
    ignore_changes = [publish]
  }

  definition = jsonencode({
    StartAt = "CheckOrders"
    States = {
      CheckOrders = {
        Type = "Choice"
        Choices = [{
          Variable  = "$.orders"
          IsPresent = true
          Next      = "Process"
        }]
        Default = "Done"
      }
      Process = {
        Type           = "Map"
        ItemsPath      = "$.orders"
        MaxConcurrency = 4
        ItemProcessor = {
          ProcessorConfig = { Mode = "INLINE" }
          StartAt         = "Invoke"
          States = {
            Invoke = {
              Type     = "Task"
              Resource = "arn:aws:states:::lambda:invoke"
              Parameters = {
                FunctionName = aws_lambda_function.worker.arn
                "Payload.$"  = "$"
              }
              Retry = [{
                ErrorEquals     = ["Lambda.ServiceException"]
                IntervalSeconds = 2
                MaxAttempts     = 2
              }]
              Catch = [{
                ErrorEquals = ["States.ALL"]
                Next        = "RecordFailure"
              }]
              End = true
            }
            RecordFailure = { Type = "Pass", End = true }
          }
        }
        Next = "Done"
      }
      Done = { Type = "Succeed" }
    }
  })

  tags = {
    team = "orders"
  }
}

resource "aws_sfn_activity" "review" {
  name = "order-review"
  tags = {
    team = "orders"
  }
}

resource "aws_sfn_alias" "live" {
  name        = "live"
  description = "Published order workflow"

  routing_configuration {
    state_machine_version_arn = aws_sfn_state_machine.workflow.state_machine_version_arn
    weight                    = 100
  }
}

resource "aws_sfn_state_machine" "totals" {
  name     = "order-totals"
  role_arn = aws_iam_role.workflow.arn

  definition = jsonencode({
    QueryLanguage = "JSONata"
    StartAt       = "Total"
    States = {
      Total = {
        Type   = "Pass"
        Assign = { orderCount = "{% $count($states.input.orders) %}" }
        Output = { total = "{% $sum($states.input.orders.price) %}" }
        Next   = "Classify"
      }
      Classify = {
        Type = "Choice"
        Choices = [{
          Condition = "{% $states.input.total > 100 %}"
          Output    = { size = "large", total = "{% $states.input.total %}", orders = "{% $orderCount %}" }
          Next      = "Review"
        }]
        Default = "Approve"
      }
      Review  = { Type = "Succeed" }
      Approve = { Type = "Pass", Output = { size = "small", orders = "{% $orderCount %}" }, End = true }
    }
  })
}

resource "aws_s3_bucket" "batches" {
  bucket        = "order-batches"
  force_destroy = true
}

resource "aws_s3_object" "orders" {
  bucket  = aws_s3_bucket.batches.bucket
  key     = "orders.csv"
  content = "id,price\n1,40\n2,75\n3,12\n"
}

resource "aws_iam_role_policy" "workflow_data" {
  name = "workflow-data"
  role = aws_iam_role.workflow.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["s3:GetObject", "s3:PutObject", "s3:ListBucket"]
        Resource = [aws_s3_bucket.batches.arn, "${aws_s3_bucket.batches.arn}/*"]
      },
      {
        Effect   = "Allow"
        Action   = ["states:StartExecution", "states:DescribeExecution"]
        Resource = "arn:aws:states:*:*:*:bulk-orders*"
      },
    ]
  })
}

resource "aws_sfn_state_machine" "bulk" {
  name     = "bulk-orders"
  role_arn = aws_iam_role.workflow.arn

  definition = jsonencode({
    QueryLanguage = "JSONata"
    StartAt       = "Fan"
    States = {
      Fan = {
        Type                       = "Map"
        Label                      = "Fan"
        MaxConcurrency             = 10
        ToleratedFailurePercentage = 5
        ItemReader = {
          Resource     = "arn:aws:states:::s3:getObject"
          ReaderConfig = { InputType = "CSV", CSVHeaderLocation = "FIRST_ROW" }
          Arguments    = { Bucket = aws_s3_bucket.batches.bucket, Key = aws_s3_object.orders.key }
        }
        ItemBatcher = { MaxItemsPerBatch = 100 }
        ItemProcessor = {
          ProcessorConfig = { Mode = "DISTRIBUTED", ExecutionType = "EXPRESS" }
          StartAt         = "Count"
          States = {
            Count = { Type = "Pass", Output = { count = "{% $count($states.input.Items) %}" }, End = true }
          }
        }
        ResultWriter = {
          Resource  = "arn:aws:states:::s3:putObject"
          Arguments = { Bucket = aws_s3_bucket.batches.bucket, Prefix = "results" }
        }
        End = true
      }
    }
  })
}

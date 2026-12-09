# Run stackyard aws terraform apply, then send a message through the deployed API:
#   curl -X POST --data 'hello' "$(stackyard aws terraform output -raw jobs_url)"
# GET /whoami requires a JWT from the members user pool. GET /private goes
# through a VPC link to the instances of a Cloud Map service. The instance
# registered here has nothing behind it: register one that answers, then call
# the route:
#   aws servicediscovery register-instance --service-id "$(stackyard aws terraform output -raw private_service_id)" \
#     --instance-id local --attributes AWS_INSTANCE_IPV4=127.0.0.1,AWS_INSTANCE_PORT=8080
#   curl "$(stackyard aws terraform output -raw private_url)"
# Set edge_url to the aws-local endpoint when it uses a port other than 4566.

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
  region = "us-east-1"
}

variable "edge_url" {
  type    = string
  default = "http://localhost:4566"
}

resource "aws_iam_role" "handler" {
  name = "http-api-handler"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}

data "archive_file" "handler" {
  type        = "zip"
  output_path = "${path.module}/handler.zip"
  source {
    filename = "handler.py"
    content  = <<-PY
      def handler(event, context):
          return event["requestContext"]["authorizer"]["jwt"]["claims"]
    PY
  }
}

resource "aws_lambda_function" "handler" {
  function_name = "http-api-whoami"
  role          = aws_iam_role.handler.arn
  filename      = data.archive_file.handler.output_path
  runtime       = "python3.13"
  handler       = "handler.handler"
  code_sha256   = data.archive_file.handler.output_base64sha256
}

resource "aws_lambda_permission" "gateway" {
  statement_id  = "AllowHttpApi"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.handler.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.example.execution_arn}/*/*"
}

resource "aws_cognito_user_pool" "members" {
  name = "http-api-members"
}

resource "aws_cognito_user_pool_client" "web" {
  name                = "web"
  user_pool_id        = aws_cognito_user_pool.members.id
  explicit_auth_flows = ["ALLOW_USER_PASSWORD_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"]
}

resource "aws_sqs_queue" "jobs" {
  name = "http-api-jobs"
}

resource "aws_iam_role" "gateway" {
  name = "http-api-jobs"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "apigateway.amazonaws.com" }
    }]
  })
}

resource "aws_iam_role_policy" "jobs" {
  name = "send-jobs"
  role = aws_iam_role.gateway.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "sqs:SendMessage"
      Resource = aws_sqs_queue.jobs.arn
    }]
  })
}

resource "aws_cloudwatch_log_group" "access" {
  name = "/aws/apigateway/http-example"
}

resource "aws_apigatewayv2_api" "example" {
  name          = "http-example"
  protocol_type = "HTTP"

  cors_configuration {
    allow_origins = ["https://app.example.test"]
    allow_methods = ["GET", "POST"]
    allow_headers = ["authorization", "content-type"]
    max_age       = 300
  }

  tags = { Example = "http-api" }
}

resource "aws_apigatewayv2_integration" "handler" {
  api_id                 = aws_apigatewayv2_api.example.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_function.handler.invoke_arn
  payload_format_version = "2.0"
}

resource "aws_apigatewayv2_integration" "jobs" {
  api_id                 = aws_apigatewayv2_api.example.id
  integration_type       = "AWS_PROXY"
  integration_subtype    = "SQS-SendMessage"
  credentials_arn        = aws_iam_role.gateway.arn
  payload_format_version = "1.0"
  request_parameters = {
    QueueUrl    = aws_sqs_queue.jobs.url
    MessageBody = "$request.body"
  }
  depends_on = [aws_iam_role_policy.jobs]
}

resource "aws_apigatewayv2_authorizer" "members" {
  api_id           = aws_apigatewayv2_api.example.id
  name             = "members"
  authorizer_type  = "JWT"
  identity_sources = ["$request.header.Authorization"]

  jwt_configuration {
    audience = [aws_cognito_user_pool_client.web.id]
    issuer   = "${var.edge_url}/${aws_cognito_user_pool.members.id}"
  }
}

resource "aws_apigatewayv2_route" "whoami" {
  api_id             = aws_apigatewayv2_api.example.id
  route_key          = "GET /whoami"
  target             = "integrations/${aws_apigatewayv2_integration.handler.id}"
  authorization_type = "JWT"
  authorizer_id      = aws_apigatewayv2_authorizer.members.id
}

resource "aws_apigatewayv2_route" "jobs" {
  api_id    = aws_apigatewayv2_api.example.id
  route_key = "POST /jobs"
  target    = "integrations/${aws_apigatewayv2_integration.jobs.id}"
}

# A private integration: the VPC link reaches the instances that Cloud Map
# holds for a service. The VPC link's subnets are stored, not used.
resource "aws_vpc" "private" {
  cidr_block = "10.50.0.0/16"
}

data "aws_availability_zones" "local" {}

resource "aws_subnet" "private" {
  vpc_id            = aws_vpc.private.id
  cidr_block        = "10.50.1.0/24"
  availability_zone = data.aws_availability_zones.local.names[0]
}

resource "aws_security_group" "private" {
  name   = "http-example-vpc-link"
  vpc_id = aws_vpc.private.id
}

resource "aws_apigatewayv2_vpc_link" "private" {
  name               = "http-example"
  subnet_ids         = [aws_subnet.private.id]
  security_group_ids = [aws_security_group.private.id]
}

resource "aws_service_discovery_http_namespace" "private" {
  name = "http-example"
}

resource "aws_service_discovery_service" "private" {
  name         = "backend"
  namespace_id = aws_service_discovery_http_namespace.private.id
}

resource "aws_service_discovery_instance" "private" {
  instance_id = "backend-1"
  service_id  = aws_service_discovery_service.private.id
  attributes = {
    AWS_INSTANCE_IPV4 = "127.0.0.1"
    AWS_INSTANCE_PORT = "8080"
  }
}

resource "aws_apigatewayv2_integration" "private" {
  api_id                 = aws_apigatewayv2_api.example.id
  integration_type       = "HTTP_PROXY"
  integration_method     = "ANY"
  integration_uri        = aws_service_discovery_service.private.arn
  connection_type        = "VPC_LINK"
  connection_id          = aws_apigatewayv2_vpc_link.private.id
  payload_format_version = "1.0"
}

resource "aws_apigatewayv2_route" "private" {
  api_id    = aws_apigatewayv2_api.example.id
  route_key = "GET /private"
  target    = "integrations/${aws_apigatewayv2_integration.private.id}"
}

resource "aws_apigatewayv2_stage" "default" {
  api_id      = aws_apigatewayv2_api.example.id
  name        = "$default"
  auto_deploy = true

  access_log_settings {
    destination_arn = aws_cloudwatch_log_group.access.arn
    format = jsonencode({
      requestId = "$context.requestId"
      routeKey  = "$context.routeKey"
      status    = "$context.status"
    })
  }
}

output "api_id" {
  value = aws_apigatewayv2_api.example.id
}

output "stage_import_id" {
  value = "${aws_apigatewayv2_api.example.id}/${aws_apigatewayv2_stage.default.name}"
}

output "jobs_url" {
  value = "${var.edge_url}/_aws-local/execute-api/${aws_apigatewayv2_api.example.id}/jobs"
}

output "private_service_id" {
  value = aws_service_discovery_service.private.id
}

output "private_instance_import_id" {
  value = "${aws_service_discovery_service.private.id}/${aws_service_discovery_instance.private.instance_id}"
}

output "private_url" {
  value = "${var.edge_url}/_aws-local/execute-api/${aws_apigatewayv2_api.example.id}/private"
}

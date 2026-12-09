# A REST API with a Lambda proxy under /items/{proxy+}, a mock with a mapping
# template at /ping, a Lambda authorizer on /secure, a stage with variables, an
# API key and usage plan, and a second API built from an OpenAPI document.
# Run it with `stackyard aws terraform apply`, then call a stage by its invoke URL:
#   curl "$(stackyard aws terraform output -raw ping_url)?q=hello"
# Stages are served at http://<api-id>.execute-api.eu-west-1.localhost:4566/<stage>/
# and, where *.localhost doesn't resolve, at
# http://localhost:4566/_aws-local/execute-api/<api-id>/<stage>/.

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

# ---- the function behind the API ----

resource "aws_iam_role" "handler" {
  name = "api-handler"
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
      import json

      def handler(event, context):
          if event.get("type") == "TOKEN":
              effect = "Allow" if event["authorizationToken"] == "let-me-in" else "Deny"
              return {
                  "principalId": "tester",
                  "policyDocument": {
                      "Version": "2012-10-17",
                      "Statement": [{"Action": "execute-api:Invoke", "Effect": effect, "Resource": event["methodArn"]}],
                  },
              }
          return {"statusCode": 200, "headers": {"Content-Type": "application/json"}, "body": json.dumps({"path": event["path"], "proxy": event["pathParameters"]})}
    PY
  }
}

resource "aws_lambda_function" "handler" {
  function_name = "api-handler"
  role          = aws_iam_role.handler.arn
  filename      = data.archive_file.handler.output_path
  runtime       = "python3.13"
  handler       = "handler.handler"
  code_sha256   = data.archive_file.handler.output_base64sha256

  lifecycle {
    ignore_changes = [filename]
  }
}

resource "aws_lambda_permission" "api" {
  statement_id  = "AllowAPIGateway"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.handler.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_api_gateway_rest_api.api.execution_arn}/*/*"
}

# ---- the API ----

resource "aws_api_gateway_rest_api" "api" {
  name        = "shop"
  description = "A REST API served by aws-local"

  endpoint_configuration {
    types = ["REGIONAL"]
  }
}

# /items/{proxy+}: every method goes to the function.
resource "aws_api_gateway_resource" "items" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "items"
}

resource "aws_api_gateway_resource" "proxy" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_resource.items.id
  path_part   = "{proxy+}"
}

resource "aws_api_gateway_method" "proxy" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = aws_api_gateway_resource.proxy.id
  http_method   = "ANY"
  authorization = "NONE"

  request_parameters = {
    "method.request.path.proxy" = true
  }
}

resource "aws_api_gateway_integration" "proxy" {
  rest_api_id             = aws_api_gateway_rest_api.api.id
  resource_id             = aws_api_gateway_resource.proxy.id
  http_method             = aws_api_gateway_method.proxy.http_method
  integration_http_method = "POST"
  type                    = "AWS_PROXY"
  uri                     = aws_lambda_function.handler.invoke_arn
}

# /ping: a mock that answers from a mapping template.
resource "aws_api_gateway_resource" "ping" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "ping"
}

resource "aws_api_gateway_method" "ping" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = aws_api_gateway_resource.ping.id
  http_method   = "GET"
  authorization = "NONE"
}

resource "aws_api_gateway_integration" "ping" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.ping.id
  http_method = aws_api_gateway_method.ping.http_method
  type        = "MOCK"

  request_templates = {
    "application/json" = jsonencode({ statusCode = 200 })
  }
}

resource "aws_api_gateway_method_response" "ping_ok" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.ping.id
  http_method = aws_api_gateway_method.ping.http_method
  status_code = "200"
}

resource "aws_api_gateway_integration_response" "ping_ok" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.ping.id
  http_method = aws_api_gateway_method.ping.http_method
  status_code = aws_api_gateway_method_response.ping_ok.status_code

  response_templates = {
    "application/json" = "{\"pong\": \"$input.params('q')\", \"stage\": \"$stageVariables.greeting\"}"
  }

  depends_on = [aws_api_gateway_integration.ping]
}

# /secure: a Lambda authorizer reads the Authorization header.
resource "aws_api_gateway_authorizer" "token" {
  name                   = "token"
  rest_api_id            = aws_api_gateway_rest_api.api.id
  type                   = "TOKEN"
  authorizer_uri         = aws_lambda_function.handler.invoke_arn
  identity_source        = "method.request.header.Authorization"
  authorizer_result_ttl_in_seconds = 60
}

resource "aws_api_gateway_resource" "secure" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "secure"
}

resource "aws_api_gateway_method" "secure" {
  rest_api_id    = aws_api_gateway_rest_api.api.id
  resource_id    = aws_api_gateway_resource.secure.id
  http_method    = "GET"
  authorization  = "CUSTOM"
  authorizer_id  = aws_api_gateway_authorizer.token.id
  api_key_required = true
}

resource "aws_api_gateway_integration" "secure" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.secure.id
  http_method = aws_api_gateway_method.secure.http_method
  type        = "MOCK"

  request_templates = {
    "application/json" = jsonencode({ statusCode = 200 })
  }
}

resource "aws_api_gateway_method_response" "secure_ok" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.secure.id
  http_method = aws_api_gateway_method.secure.http_method
  status_code = "200"
}

resource "aws_api_gateway_integration_response" "secure_ok" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.secure.id
  http_method = aws_api_gateway_method.secure.http_method
  status_code = aws_api_gateway_method_response.secure_ok.status_code

  response_templates = {
    "application/json" = "{\"who\": \"$context.authorizer.principalId\"}"
  }

  depends_on = [aws_api_gateway_integration.secure]
}

# ---- deployment, stage, key and plan ----

# /members: a Cognito user pool authorizer checks the ID token.
resource "aws_cognito_user_pool" "users" {
  name = "api-users"
}

resource "aws_api_gateway_authorizer" "cognito" {
  name          = "cognito"
  rest_api_id   = aws_api_gateway_rest_api.api.id
  type          = "COGNITO_USER_POOLS"
  provider_arns = [aws_cognito_user_pool.users.arn]
}

resource "aws_api_gateway_resource" "members" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  parent_id   = aws_api_gateway_rest_api.api.root_resource_id
  path_part   = "members"
}

resource "aws_api_gateway_method" "members" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  resource_id   = aws_api_gateway_resource.members.id
  http_method   = "GET"
  authorization = "COGNITO_USER_POOLS"
  authorizer_id = aws_api_gateway_authorizer.cognito.id
}

resource "aws_api_gateway_integration" "members" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.members.id
  http_method = aws_api_gateway_method.members.http_method
  type        = "MOCK"

  request_templates = {
    "application/json" = jsonencode({ statusCode = 200 })
  }
}

resource "aws_api_gateway_method_response" "members_ok" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.members.id
  http_method = aws_api_gateway_method.members.http_method
  status_code = "200"
}

resource "aws_api_gateway_integration_response" "members_ok" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  resource_id = aws_api_gateway_resource.members.id
  http_method = aws_api_gateway_method.members.http_method
  status_code = aws_api_gateway_method_response.members_ok.status_code

  response_templates = {
    "application/json" = "{\"email\": \"$context.authorizer.claims.email\"}"
  }

  depends_on = [aws_api_gateway_integration.members]
}

resource "aws_api_gateway_deployment" "api" {
  rest_api_id = aws_api_gateway_rest_api.api.id

  # A new deployment whenever the API's definition changes.
  triggers = {
    redeployment = sha1(jsonencode([
      aws_api_gateway_resource.proxy.id,
      aws_api_gateway_method.proxy.id,
      aws_api_gateway_integration.proxy.id,
      aws_api_gateway_integration.ping.id,
      aws_api_gateway_integration_response.ping_ok.id,
      aws_api_gateway_integration.secure.id,
      aws_api_gateway_integration_response.secure_ok.id,
      aws_api_gateway_integration.members.id,
      aws_api_gateway_integration_response.members_ok.id,
    ]))
  }

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_api_gateway_stage" "prod" {
  rest_api_id   = aws_api_gateway_rest_api.api.id
  deployment_id = aws_api_gateway_deployment.api.id
  stage_name    = "prod"

  variables = {
    greeting = "hello"
  }

  tags = { team = "platform" }
}

resource "aws_api_gateway_method_settings" "all" {
  rest_api_id = aws_api_gateway_rest_api.api.id
  stage_name  = aws_api_gateway_stage.prod.stage_name
  method_path = "*/*"

  settings {
    metrics_enabled = true
  }
}

resource "aws_api_gateway_api_key" "client" {
  name = "client"
}

resource "aws_api_gateway_usage_plan" "standard" {
  name = "standard"

  api_stages {
    api_id = aws_api_gateway_rest_api.api.id
    stage  = aws_api_gateway_stage.prod.stage_name
  }

  quota_settings {
    limit  = 1000
    period = "DAY"
  }

  throttle_settings {
    burst_limit = 20
    rate_limit  = 10
  }
}

resource "aws_api_gateway_usage_plan_key" "client" {
  key_id        = aws_api_gateway_api_key.client.id
  key_type      = "API_KEY"
  usage_plan_id = aws_api_gateway_usage_plan.standard.id
}

# A custom domain name and mapping. aws-local serves them over plain HTTP by Host header
# (see ../apigateway-advanced).
resource "aws_api_gateway_domain_name" "shop" {
  domain_name              = "shop.example.com"
  regional_certificate_arn = "arn:aws:acm:eu-west-1:000000000000:certificate/00000000-0000-0000-0000-000000000000"

  endpoint_configuration {
    types = ["REGIONAL"]
  }
}

resource "aws_api_gateway_base_path_mapping" "shop" {
  api_id      = aws_api_gateway_rest_api.api.id
  stage_name  = aws_api_gateway_stage.prod.stage_name
  domain_name = aws_api_gateway_domain_name.shop.domain_name
  base_path   = "v1"
}

# ---- a second API, built from an OpenAPI document ----

resource "aws_api_gateway_rest_api" "imported" {
  name = "hello-openapi"

  body = jsonencode({
    openapi = "3.0.1"
    info    = { title = "hello-openapi", version = "1.0" }
    paths = {
      "/hello" = {
        get = {
          responses = { "200" = { description = "A greeting" } }
          x-amazon-apigateway-integration = {
            type                = "mock"
            requestTemplates    = { "application/json" = "{\"statusCode\": 200}" }
            passthroughBehavior = "when_no_match"
            responses = {
              default = {
                statusCode        = "200"
                responseTemplates = { "application/json" = "{\"hello\": \"world\"}" }
              }
            }
          }
        }
      }
    }
  })

  endpoint_configuration {
    types = ["REGIONAL"]
  }
}

resource "aws_api_gateway_deployment" "imported" {
  rest_api_id = aws_api_gateway_rest_api.imported.id

  triggers = {
    redeployment = sha1(aws_api_gateway_rest_api.imported.body)
  }

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_api_gateway_stage" "imported" {
  rest_api_id   = aws_api_gateway_rest_api.imported.id
  deployment_id = aws_api_gateway_deployment.imported.id
  stage_name    = "v1"
}

output "ping_url" {
  value = "${aws_api_gateway_stage.prod.invoke_url}/ping"
}

output "hello_url" {
  value = "${aws_api_gateway_stage.imported.invoke_url}/hello"
}

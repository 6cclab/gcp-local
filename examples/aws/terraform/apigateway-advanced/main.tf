# API Gateway beyond the basics, all served by aws-local:
#   - a REST API with two stages behind one custom domain name (store.example.com),
#     one with a response cache and one with a canary;
#   - an HTTP API with throttling on a route and on the stage;
#   - a WebSocket API with routes, a stage and a custom domain mapping.
# Run it with `stackyard aws terraform apply`. Custom domains are served over plain
# HTTP, by Host header (or <name>.localhost), so the certificate ARNs are never
# checked:
#   curl -H 'Host: store.example.com' "http://localhost:4566/blue/hello?q=cache"
#   curl -H 'Host: store.example.com' "http://localhost:4566/green/hello?q=canary"
# The WebSocket endpoint is
#   ws://<api-id>.execute-api.us-east-1.localhost:4566/prod
# Post to a connection with the AWS SDK's ApiGatewayManagementApi, with its endpoint set to
#   http://localhost:4566/_aws-local/execute-api/<api-id>/prod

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

locals {
  certificate_arn = "arn:aws:acm:us-east-1:000000000000:certificate/00000000-0000-0000-0000-000000000000"
}

# ---- a REST API: /hello answers from a mock, with a cache and a canary ----

resource "aws_api_gateway_rest_api" "store" {
  name = "store"
}

resource "aws_api_gateway_resource" "hello" {
  rest_api_id = aws_api_gateway_rest_api.store.id
  parent_id   = aws_api_gateway_rest_api.store.root_resource_id
  path_part   = "hello"
}

resource "aws_api_gateway_method" "hello" {
  rest_api_id   = aws_api_gateway_rest_api.store.id
  resource_id   = aws_api_gateway_resource.hello.id
  http_method   = "GET"
  authorization = "NONE"

  request_parameters = {
    "method.request.querystring.q" = false
  }
}

resource "aws_api_gateway_integration" "hello" {
  rest_api_id = aws_api_gateway_rest_api.store.id
  resource_id = aws_api_gateway_resource.hello.id
  http_method = aws_api_gateway_method.hello.http_method
  type        = "MOCK"

  # The cache keeps one response for each value of q.
  cache_key_parameters = ["method.request.querystring.q"]

  request_templates = {
    "application/json" = jsonencode({ statusCode = 200 })
  }
}

resource "aws_api_gateway_method_response" "hello_ok" {
  rest_api_id = aws_api_gateway_rest_api.store.id
  resource_id = aws_api_gateway_resource.hello.id
  http_method = aws_api_gateway_method.hello.http_method
  status_code = "200"
}

resource "aws_api_gateway_integration_response" "hello_ok" {
  rest_api_id = aws_api_gateway_rest_api.store.id
  resource_id = aws_api_gateway_resource.hello.id
  http_method = aws_api_gateway_method.hello.http_method
  status_code = aws_api_gateway_method_response.hello_ok.status_code

  # The integration has to exist first; nothing else in this block refers to it.
  depends_on = [aws_api_gateway_integration.hello]

  # $context.requestTimeEpoch changes with each request the integration answers, so
  # a cached response shows by repeating it.
  response_templates = {
    "application/json" = "{\"q\": \"$input.params('q')\", \"release\": \"$stageVariables.release\", \"at\": $context.requestTimeEpoch}"
  }
}

resource "aws_api_gateway_deployment" "store" {
  rest_api_id = aws_api_gateway_rest_api.store.id

  triggers = {
    redeployment = sha1(jsonencode([
      aws_api_gateway_integration.hello.id,
      aws_api_gateway_integration_response.hello_ok.id,
    ]))
  }

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_api_gateway_stage" "blue" {
  rest_api_id   = aws_api_gateway_rest_api.store.id
  deployment_id = aws_api_gateway_deployment.store.id
  stage_name    = "blue"

  cache_cluster_enabled = true
  cache_cluster_size    = "0.5"

  variables = {
    release = "blue"
  }
}

resource "aws_api_gateway_method_settings" "blue" {
  rest_api_id = aws_api_gateway_rest_api.store.id
  stage_name  = aws_api_gateway_stage.blue.stage_name
  method_path = "*/*"

  settings {
    caching_enabled      = true
    cache_ttl_in_seconds = 60
  }
}

resource "aws_api_gateway_stage" "green" {
  rest_api_id   = aws_api_gateway_rest_api.store.id
  deployment_id = aws_api_gateway_deployment.store.id
  stage_name    = "green"

  variables = {
    release = "green"
  }

  # Half the requests go to the canary, with its own value for release.
  canary_settings {
    deployment_id   = aws_api_gateway_deployment.store.id
    percent_traffic = 50
    stage_variable_overrides = {
      release = "canary"
    }
  }
}

resource "aws_api_gateway_domain_name" "store" {
  domain_name              = "store.example.com"
  regional_certificate_arn = local.certificate_arn

  endpoint_configuration {
    types = ["REGIONAL"]
  }
}

resource "aws_api_gateway_base_path_mapping" "blue" {
  api_id      = aws_api_gateway_rest_api.store.id
  stage_name  = aws_api_gateway_stage.blue.stage_name
  domain_name = aws_api_gateway_domain_name.store.domain_name
  base_path   = "blue"
}

resource "aws_api_gateway_base_path_mapping" "green" {
  api_id      = aws_api_gateway_rest_api.store.id
  stage_name  = aws_api_gateway_stage.green.stage_name
  domain_name = aws_api_gateway_domain_name.store.domain_name
  base_path   = "green"
}

# ---- an HTTP API with throttling ----

resource "aws_apigatewayv2_api" "http" {
  name          = "throttled"
  protocol_type = "HTTP"
}

resource "aws_apigatewayv2_integration" "http" {
  api_id                 = aws_apigatewayv2_api.http.id
  integration_type       = "HTTP_PROXY"
  integration_method     = "ANY"
  integration_uri        = "http://127.0.0.1:9/"
  payload_format_version = "1.0"
}

resource "aws_apigatewayv2_route" "ping" {
  api_id    = aws_apigatewayv2_api.http.id
  route_key = "GET /ping"
  target    = "integrations/${aws_apigatewayv2_integration.http.id}"
}

resource "aws_apigatewayv2_stage" "http" {
  api_id      = aws_apigatewayv2_api.http.id
  name        = "$default"
  auto_deploy = true

  # Every route gets 5 requests a second with a burst of 10. /ping gets a burst of 2 and
  # a token every ten seconds.
  default_route_settings {
    throttling_burst_limit = 10
    throttling_rate_limit  = 5
  }

  route_settings {
    route_key              = aws_apigatewayv2_route.ping.route_key
    throttling_burst_limit = 2
    throttling_rate_limit  = 0.1
  }
}

# ---- a WebSocket API ----

resource "aws_apigatewayv2_api" "ws" {
  name                       = "chat"
  protocol_type              = "WEBSOCKET"
  route_selection_expression = "$request.body.action"
}

# A mock integration answers every message with its connection's ID.
resource "aws_apigatewayv2_integration" "ws" {
  api_id                        = aws_apigatewayv2_api.ws.id
  integration_type              = "MOCK"
  template_selection_expression = "\\$default"

  request_templates = {
    "$default" = jsonencode({ statusCode = 200 })
  }
}

resource "aws_apigatewayv2_integration_response" "ws" {
  api_id                   = aws_apigatewayv2_api.ws.id
  integration_id           = aws_apigatewayv2_integration.ws.id
  integration_response_key = "$default"

  response_templates = {
    "$default" = "{\"connectionId\": \"$context.connectionId\"}"
  }
}

resource "aws_apigatewayv2_route" "connect" {
  api_id    = aws_apigatewayv2_api.ws.id
  route_key = "$connect"
  target    = "integrations/${aws_apigatewayv2_integration.ws.id}"
}

resource "aws_apigatewayv2_route" "disconnect" {
  api_id    = aws_apigatewayv2_api.ws.id
  route_key = "$disconnect"
  target    = "integrations/${aws_apigatewayv2_integration.ws.id}"
}

resource "aws_apigatewayv2_route" "default" {
  api_id                              = aws_apigatewayv2_api.ws.id
  route_key                           = "$default"
  target                              = "integrations/${aws_apigatewayv2_integration.ws.id}"
  route_response_selection_expression = "$default"
}

resource "aws_apigatewayv2_route_response" "default" {
  api_id             = aws_apigatewayv2_api.ws.id
  route_id           = aws_apigatewayv2_route.default.id
  route_response_key = "$default"
}

resource "aws_apigatewayv2_stage" "ws" {
  api_id      = aws_apigatewayv2_api.ws.id
  name        = "prod"
  auto_deploy = true

  depends_on = [
    aws_apigatewayv2_route.connect,
    aws_apigatewayv2_route.disconnect,
    aws_apigatewayv2_route_response.default,
    aws_apigatewayv2_integration_response.ws,
  ]
}

# ---- one custom domain for the HTTP and WebSocket APIs ----

resource "aws_apigatewayv2_domain_name" "api" {
  domain_name = "api.example.com"

  domain_name_configuration {
    certificate_arn = local.certificate_arn
    endpoint_type   = "REGIONAL"
    security_policy = "TLS_1_2"
  }
}

resource "aws_apigatewayv2_api_mapping" "http" {
  api_id          = aws_apigatewayv2_api.http.id
  domain_name     = aws_apigatewayv2_domain_name.api.id
  stage           = aws_apigatewayv2_stage.http.id
  api_mapping_key = "http"
}

resource "aws_apigatewayv2_api_mapping" "ws" {
  api_id          = aws_apigatewayv2_api.ws.id
  domain_name     = aws_apigatewayv2_domain_name.api.id
  stage           = aws_apigatewayv2_stage.ws.id
  api_mapping_key = "ws"
}

output "rest_api_id" {
  value = aws_api_gateway_rest_api.store.id
}

output "http_api_id" {
  value = aws_apigatewayv2_api.http.id
}

output "ws_api_id" {
  value = aws_apigatewayv2_api.ws.id
}

output "ws_endpoint" {
  value = "${aws_apigatewayv2_api.ws.api_endpoint}/${aws_apigatewayv2_stage.ws.name}"
}

output "ws_stage_import_id" {
  value = "${aws_apigatewayv2_api.ws.id}/${aws_apigatewayv2_stage.ws.name}"
}

output "ws_mapping_import_id" {
  value = "${aws_apigatewayv2_api_mapping.ws.id}/${aws_apigatewayv2_domain_name.api.id}"
}

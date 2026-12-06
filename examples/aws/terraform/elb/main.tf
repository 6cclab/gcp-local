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

locals {
  subnets = ["subnet-00000000000000001", "subnet-00000000000000002"]
  vpc     = "vpc-00000000000000000"
}

resource "aws_lb" "app" {
  name               = "local-app"
  load_balancer_type = "application"
  subnets            = local.subnets
  tags               = { Example = "elb" }

  access_logs {
    bucket  = aws_s3_bucket.logs.id
    prefix  = "alb"
    enabled = true
  }

  depends_on = [aws_s3_bucket_policy.logs]
}

resource "aws_lb" "network" {
  name               = "local-network"
  load_balancer_type = "network"
  subnets            = local.subnets
}

resource "aws_lb_target_group" "ip" {
  name        = "local-http"
  target_type = "ip"
  vpc_id      = local.vpc
  protocol    = "HTTP"
  port        = 8080

  health_check {
    path    = "/health"
    matcher = "200-204"
  }
}

resource "aws_lb_target_group" "lambda" {
  name        = "local-function"
  target_type = "lambda"
}

resource "aws_lb_target_group" "tcp" {
  name        = "local-tcp"
  target_type = "ip"
  vpc_id      = local.vpc
  protocol    = "TCP"
  port        = 9000
}

resource "aws_lb_listener" "http" {
  load_balancer_arn = aws_lb.app.arn
  port              = 80
  protocol          = "HTTP"

  default_action {
    type = "fixed-response"
    fixed_response {
      content_type = "text/plain"
      message_body = "aws-local ALB"
      status_code  = "200"
    }
  }
}

resource "aws_lb_listener_rule" "ip" {
  listener_arn = aws_lb_listener.http.arn
  priority     = 10

  action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.ip.arn
  }

  condition {
    host_header {
      values = ["app.example.test"]
    }
  }

  condition {
    path_pattern {
      values = ["/ip/*"]
    }
  }
}

resource "aws_lb_listener_rule" "lambda" {
  listener_arn = aws_lb_listener.http.arn
  priority     = 20

  action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.lambda.arn
  }

  condition {
    path_pattern {
      values = ["/function"]
    }
  }
}

resource "aws_lb_listener" "tcp" {
  load_balancer_arn = aws_lb.network.arn
  port              = 9000
  protocol          = "TCP"

  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.tcp.arn
  }
}

resource "aws_iam_role" "handler" {
  name = "local-elb-handler"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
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
          return {"statusCode": 200, "headers": {"content-type": "text/plain"}, "body": event["path"]}
    PY
  }
}

resource "aws_lambda_function" "handler" {
  function_name    = "local-elb-handler"
  role             = aws_iam_role.handler.arn
  filename         = data.archive_file.handler.output_path
  source_code_hash = data.archive_file.handler.output_base64sha256
  runtime          = "python3.13"
  handler          = "handler.handler"
}

resource "aws_lambda_permission" "elb" {
  statement_id  = "AllowELB"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.handler.function_name
  principal     = "elasticloadbalancing.amazonaws.com"
  source_arn    = aws_lb_target_group.lambda.arn
}

resource "aws_lb_target_group_attachment" "lambda" {
  target_group_arn = aws_lb_target_group.lambda.arn
  target_id        = aws_lambda_function.handler.arn
  depends_on       = [aws_lambda_permission.elb]
}

resource "aws_lb_target_group_attachment" "ip" {
  target_group_arn = aws_lb_target_group.ip.arn
  target_id        = "127.0.0.1"
}

output "app_arn" {
  value = aws_lb.app.arn
}

output "listener_arn" {
  value = aws_lb_listener.http.arn
}

output "ip_group_arn" {
  value = aws_lb_target_group.ip.arn
}

output "ip_rule_arn" {
  value = aws_lb_listener_rule.ip.arn
}

resource "aws_acm_certificate" "app" {
  domain_name       = "app.example.test"
  validation_method = "EMAIL"
}

resource "aws_lb_listener" "https" {
  load_balancer_arn = aws_lb.app.arn
  port              = 443
  protocol          = "HTTPS"
  certificate_arn   = aws_acm_certificate.app.arn
  ssl_policy        = "ELBSecurityPolicy-TLS13-1-2-2021-06"

  default_action {
    type = "fixed-response"
    fixed_response {
      content_type = "text/plain"
      message_body = "aws-local HTTPS"
      status_code  = "200"
    }
  }
}

resource "aws_s3_bucket" "logs" {
  bucket = "local-elb-logs"
  # The load balancer writes access logs on its own interval, so the bucket
  # may hold some when it's destroyed.
  force_destroy = true
}

resource "aws_s3_bucket_policy" "logs" {
  bucket = aws_s3_bucket.logs.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "logdelivery.elasticloadbalancing.amazonaws.com" }
      Action    = "s3:PutObject"
      Resource  = "${aws_s3_bucket.logs.arn}/alb/AWSLogs/000000000000/*"
    }]
  })
}

resource "aws_lb_target_group" "instance" {
  name        = "local-instance"
  target_type = "instance"
  vpc_id      = local.vpc
  protocol    = "HTTP"
  port        = 8080
}

resource "aws_launch_template" "app" {
  name          = "local-elb"
  image_id      = "ami-00000000000000006"
  instance_type = "t4g.micro"
}

resource "aws_autoscaling_group" "app" {
  name               = "local-elb"
  min_size           = 0
  max_size           = 1
  desired_capacity   = 0
  availability_zones = ["us-east-1a"]
  target_group_arns  = [aws_lb_target_group.instance.arn]
  launch_template {
    id      = aws_launch_template.app.id
    version = "$Latest"
  }
}

resource "aws_ecs_cluster" "app" {
  name = "local-elb"
}

resource "aws_ecs_task_definition" "app" {
  family                   = "local-elb"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = "256"
  memory                   = "512"
  container_definitions = jsonencode([{
    name         = "app"
    image        = "node:22-alpine"
    command      = ["node", "-e", "require(\"node:http\").createServer((request, response) => response.end(\"aws-local ECS\")).listen(8080, \"0.0.0.0\")"]
    essential    = true
    portMappings = [{ containerPort = 8080, protocol = "tcp" }]
  }])
}

resource "aws_ecs_service" "app" {
  name            = "local-elb"
  cluster         = aws_ecs_cluster.app.arn
  task_definition = aws_ecs_task_definition.app.arn
  desired_count   = 0
  launch_type     = "FARGATE"
  network_configuration {
    subnets = local.subnets
  }
  load_balancer {
    target_group_arn = aws_lb_target_group.ip.arn
    container_name   = "app"
    container_port   = 8080
  }
  depends_on = [aws_lb_listener_rule.ip]
}

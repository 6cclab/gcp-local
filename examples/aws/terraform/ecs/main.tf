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

resource "aws_ecs_cluster" "demo" {
  name = "ecs-demo"
}

resource "aws_cloudwatch_log_group" "demo" {
  name = "/ecs/ecs-demo"
}

resource "aws_iam_role" "task" {
  name = "ecs-demo-task"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "ecs-tasks.amazonaws.com" }
    }]
  })
}

resource "aws_ecs_task_definition" "demo" {
  family                   = "ecs-demo"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = "256"
  memory                   = "512"
  task_role_arn            = aws_iam_role.task.arn

  container_definitions = jsonencode([
    {
      name      = "server"
      image     = "python:3.13-slim"
      essential = true
      command   = ["/bin/sh", "-ec", "mkdir -p /www; echo hello > /www/index.html; exec python -m http.server 8080 --directory /www"]
      portMappings = [{
        containerPort = 8080
        protocol      = "tcp"
      }]
      healthCheck = {
        command  = ["CMD-SHELL", "python -c \"import urllib.request; urllib.request.urlopen('http://127.0.0.1:8080/')\""]
        interval = 5
        timeout  = 2
        retries  = 3
      }
    },
    {
      name      = "client"
      image     = "alpine:latest"
      essential = false
      command   = ["/bin/sh", "-ec", "test \"$(wget -qO- http://127.0.0.1:8080/)\" = hello; echo ecs-demo-ready; sleep infinity"]
      dependsOn = [{
        containerName = "server"
        condition     = "HEALTHY"
      }]
      logConfiguration = {
        logDriver = "awslogs"
        options = {
          awslogs-group         = aws_cloudwatch_log_group.demo.name
          awslogs-region        = "eu-west-1"
          awslogs-stream-prefix = "demo"
        }
      }
    }
  ])
}

resource "aws_ecs_service" "demo" {
  name            = "ecs-demo"
  cluster         = aws_ecs_cluster.demo.arn
  task_definition = "${aws_ecs_task_definition.demo.family}:${aws_ecs_task_definition.demo.revision}"
  launch_type     = "FARGATE"
  desired_count   = 2

  lifecycle {
    # The provider does not set this local waiter option when importing a service.
    ignore_changes = [wait_for_steady_state]
  }

  network_configuration {
    subnets = ["subnet-0123456789abcdef0"]
  }
}

output "task_definition_arn" {
  value = aws_ecs_task_definition.demo.arn
}

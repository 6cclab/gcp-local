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

resource "aws_cloudformation_stack" "producer" {
  name          = "cloudformation-example"
  capabilities  = ["CAPABILITY_IAM"]
  template_body = file("${path.module}/producer.yaml")
}

resource "aws_cloudformation_stack" "consumer" {
  name          = "cloudformation-consumer"
  template_body = file("${path.module}/consumer.yaml")
  depends_on    = [aws_cloudformation_stack.producer]
}

output "queue_url" {
  value = aws_cloudformation_stack.consumer.outputs.QueueURL
}

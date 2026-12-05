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

# The template is SAM. CloudFormation expands it into a Lambda function, its
# role, an API Gateway REST API, an SQS event source mapping and a DynamoDB
# table, so the stack's resources are the expanded ones.
resource "aws_cloudformation_stack" "sam" {
  name          = "cloudformation-sam-example"
  capabilities  = ["CAPABILITY_IAM", "CAPABILITY_AUTO_EXPAND"]
  template_body = file("${path.module}/template.yaml")
}

output "api_id" {
  value = aws_cloudformation_stack.sam.outputs.ApiId
}

output "table_name" {
  value = aws_cloudformation_stack.sam.outputs.TableName
}

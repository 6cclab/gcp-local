terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.75.0"
    }
  }
}

provider "aws" {}

data "aws_ssm_parameter" "debian" {
  name = "/aws/service/debian/release/12/latest/amd64"
}

resource "aws_iam_role" "instance" {
  name = "example-ssm-managed-instance"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" }, Action = "sts:AssumeRole" }]
  })
}

resource "aws_iam_role_policy" "agent" {
  name = "update-instance-information"
  role = aws_iam_role.instance.name
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = "ssm:UpdateInstanceInformation", Resource = "*" }]
  })
}

resource "aws_iam_instance_profile" "instance" {
  name = aws_iam_role.instance.name
  role = aws_iam_role.instance.name
}

resource "aws_instance" "example" {
  ami                  = nonsensitive(data.aws_ssm_parameter.debian.value)
  instance_type        = "t3.micro"
  iam_instance_profile = aws_iam_instance_profile.instance.name

  tags = { Name = "example-ssm-managed-instance" }
}

resource "aws_ssm_document" "hello" {
  name          = "example-ssm-hello"
  document_type = "Command"
  content = jsonencode({
    schemaVersion = "2.2"
    description   = "Print a message on the managed instance"
    mainSteps = [{
      name   = "hello"
      action = "aws:runShellScript"
      inputs = { runCommand = ["echo hello from State Manager"] }
    }]
  })

  tags = { Example = "ssm" }
}

resource "aws_ssm_association" "hello" {
  name                = aws_ssm_document.hello.name
  association_name    = "example-ssm-hello"
  schedule_expression = "rate(30 minutes)"

  targets {
    key    = "InstanceIds"
    values = [aws_instance.example.id]
  }
}

output "instance_id" {
  value = aws_instance.example.id
}

output "association_id" {
  value = aws_ssm_association.hello.association_id
}

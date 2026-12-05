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
  name = "example-ec2-instance"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" }, Action = "sts:AssumeRole" }]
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
  user_data            = file("user-data.sh")

  metadata_options {
    http_tokens = "required"
  }

  tags = { Name = "example-ec2-instance" }
}

output "instance_id" {
  value = aws_instance.example.id
}

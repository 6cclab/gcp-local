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

resource "aws_route53_zone" "example" {
  name = "certificate.example.test"
}

resource "aws_acm_certificate" "example" {
  domain_name       = aws_route53_zone.example.name
  validation_method = "DNS"
  tags              = { Example = "acm" }
}

resource "aws_route53_record" "validation" {
  for_each = {
    for option in aws_acm_certificate.example.domain_validation_options : option.domain_name => option
  }
  zone_id = aws_route53_zone.example.zone_id
  name    = each.value.resource_record_name
  type    = each.value.resource_record_type
  records = [each.value.resource_record_value]
  ttl     = 60
}

resource "aws_acm_certificate_validation" "example" {
  certificate_arn         = aws_acm_certificate.example.arn
  validation_record_fqdns = [for record in aws_route53_record.validation : record.fqdn]
}

output "certificate_arn" {
  value = aws_acm_certificate.example.arn
}

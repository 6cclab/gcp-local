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
  name    = "route53.example"
  comment = "Local Route 53 example"
  tags    = { Environment = "local" }
}

resource "aws_route53_record" "www" {
  zone_id = aws_route53_zone.example.zone_id
  name    = "www.route53.example"
  type    = "A"
  ttl     = 60
  records = ["192.0.2.10"]
}

resource "aws_route53_record" "redirect" {
  zone_id = aws_route53_zone.example.zone_id
  name    = "redirect.route53.example"
  type    = "CNAME"
  ttl     = 60
  records = [aws_route53_record.www.fqdn]
}

resource "aws_route53_record" "txt" {
  zone_id = aws_route53_zone.example.zone_id
  name    = "route53.example"
  type    = "TXT"
  ttl     = 60
  records = ["local-route53"]
}

resource "aws_route53_record" "mx" {
  zone_id = aws_route53_zone.example.zone_id
  name    = "route53.example"
  type    = "MX"
  ttl     = 60
  records = ["10 mail.route53.example."]
}

resource "aws_route53_record" "weighted" {
  for_each = {
    blue  = { weight = 100, address = "192.0.2.20" }
    green = { weight = 0, address = "192.0.2.21" }
  }

  zone_id        = aws_route53_zone.example.zone_id
  name           = "weighted.route53.example"
  type           = "A"
  ttl            = 60
  records        = [each.value.address]
  set_identifier = each.key

  weighted_routing_policy {
    weight = each.value.weight
  }
}

resource "aws_route53_health_check" "primary" {
  ip_address        = "127.0.0.1"
  port              = 80
  type              = "TCP"
  failure_threshold = 1
  request_interval  = 10
  disabled          = true
  tags              = { Name = "example-primary" }
}

resource "aws_route53_record" "primary" {
  zone_id         = aws_route53_zone.example.zone_id
  name            = "failover.route53.example"
  type            = "A"
  ttl             = 60
  records         = ["192.0.2.30"]
  set_identifier  = "primary"
  health_check_id = aws_route53_health_check.primary.id

  failover_routing_policy {
    type = "PRIMARY"
  }
}

resource "aws_route53_record" "secondary" {
  zone_id        = aws_route53_zone.example.zone_id
  name           = "failover.route53.example"
  type           = "A"
  ttl            = 60
  records        = ["192.0.2.31"]
  set_identifier = "secondary"

  failover_routing_policy {
    type = "SECONDARY"
  }
}

resource "aws_route53_record" "alias" {
  zone_id = aws_route53_zone.example.zone_id
  name    = "alias.route53.example"
  type    = "A"

  alias {
    name                   = aws_route53_record.www.fqdn
    zone_id                = aws_route53_zone.example.zone_id
    evaluate_target_health = false
  }
}

output "zone_id" {
  value = aws_route53_zone.example.zone_id
}

output "www_import_id" {
  value = "${aws_route53_zone.example.zone_id}_www.route53.example_A"
}

output "health_check_id" {
  value = aws_route53_health_check.primary.id
}

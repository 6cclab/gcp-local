# Cloud Map namespaces, services and instances. Run:
#   stackyard aws terraform apply
# Then look an instance up:
#   aws servicediscovery discover-instances --namespace-name apps --service-name orders
# (the aws CLI needs --endpoint-url set to aws-local, and a host prefix it can
# resolve: it sends DiscoverInstances to "data-" plus the endpoint's host.)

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

resource "aws_vpc" "main" {
  cidr_block = "10.30.0.0/16"
}

# An HTTP namespace: instances are found with DiscoverInstances, with no DNS.
resource "aws_service_discovery_http_namespace" "apps" {
  name        = "apps"
  description = "Services found through the Cloud Map API"
  tags        = { Example = "cloudmap" }
}

# A private DNS namespace has a Route 53 private hosted zone, which keeps the
# A and SRV records of its instances.
resource "aws_service_discovery_private_dns_namespace" "internal" {
  name        = "internal.example"
  description = "Services found through DNS inside the VPC"
  vpc         = aws_vpc.main.id
}

resource "aws_service_discovery_public_dns_namespace" "public" {
  name        = "cloudmap.example.com"
  description = "Services found through public DNS"
}

resource "aws_service_discovery_service" "orders" {
  name         = "orders"
  namespace_id = aws_service_discovery_http_namespace.apps.id
}

resource "aws_service_discovery_service" "web" {
  name = "web"

  dns_config {
    namespace_id   = aws_service_discovery_private_dns_namespace.internal.id
    routing_policy = "MULTIVALUE"

    dns_records {
      ttl  = 10
      type = "A"
    }

    dns_records {
      ttl  = 10
      type = "SRV"
    }
  }
}

resource "aws_service_discovery_instance" "orders" {
  instance_id = "orders-1"
  service_id  = aws_service_discovery_service.orders.id

  attributes = {
    AWS_INSTANCE_IPV4 = "127.0.0.1"
    AWS_INSTANCE_PORT = "8080"
    stage             = "dev"
  }
}

resource "aws_service_discovery_instance" "web" {
  instance_id = "web-1"
  service_id  = aws_service_discovery_service.web.id

  attributes = {
    AWS_INSTANCE_IPV4 = "10.30.1.10"
    AWS_INSTANCE_PORT = "80"
  }
}

output "namespace_id" {
  value = aws_service_discovery_http_namespace.apps.id
}

output "service_id" {
  value = aws_service_discovery_service.orders.id
}

output "service_arn" {
  value = aws_service_discovery_service.orders.arn
}

output "instance_import_id" {
  value = "${aws_service_discovery_service.orders.id}/${aws_service_discovery_instance.orders.instance_id}"
}

output "private_zone_id" {
  value = aws_service_discovery_private_dns_namespace.internal.hosted_zone
}

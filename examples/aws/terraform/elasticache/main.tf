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

resource "aws_elasticache_cluster" "memcached" {
  cluster_id           = "local-memcached"
  engine               = "memcached"
  engine_version       = "1.6.22"
  node_type            = "cache.t3.micro"
  num_cache_nodes      = 2
  parameter_group_name = "default.memcached1.6"
}

resource "aws_elasticache_parameter_group" "redis" {
  name   = "local-redis"
  family = "redis7"

  parameter {
    name  = "maxmemory-policy"
    value = "allkeys-lru"
  }
}

resource "aws_elasticache_replication_group" "redis" {
  replication_group_id       = "local-redis"
  description                = "Redis primary and read replica"
  engine                     = "redis"
  engine_version             = "7.2"
  node_type                  = "cache.t3.micro"
  num_cache_clusters         = 2
  automatic_failover_enabled = true
  parameter_group_name       = aws_elasticache_parameter_group.redis.name
  transit_encryption_enabled = true
  auth_token                 = "local-example-token-123"

  # Import cannot recover the AUTH token. Docker may assign a different host port.
  lifecycle {
    ignore_changes = [auth_token, port]
  }
}

resource "aws_elasticache_user" "default" {
  user_id       = "local-default"
  user_name     = "default"
  engine        = "redis"
  access_string = "on ~* +@all"

  authentication_mode {
    type = "no-password-required"
  }
}

resource "aws_elasticache_user_group" "redis" {
  engine        = "redis"
  user_group_id = "local-users"
  user_ids      = [aws_elasticache_user.default.user_id]
}

output "primary" {
  value = aws_elasticache_replication_group.redis.primary_endpoint_address
}

output "reader" {
  value = aws_elasticache_replication_group.redis.reader_endpoint_address
}

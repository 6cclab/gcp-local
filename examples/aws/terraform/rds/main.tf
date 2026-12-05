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

resource "aws_db_instance" "postgres" {
  identifier          = "local-postgres"
  engine              = "postgres"
  engine_version      = "17.12"
  instance_class      = "db.t3.micro"
  allocated_storage   = 20
  db_name             = "app"
  username            = "localadmin"
  password            = "local-password"
  skip_final_snapshot = true

  lifecycle {
    ignore_changes = [password, apply_immediately]
  }
}

resource "aws_db_parameter_group" "mysql" {
  name   = "local-mysql"
  family = "mysql8.0"

  parameter {
    name         = "max_connections"
    value        = "120"
    apply_method = "immediate"
  }
}

resource "aws_db_subnet_group" "mysql" {
  name       = "local-mysql"
  subnet_ids = ["subnet-00000000000000001", "subnet-00000000000000002"]
}

resource "aws_db_instance" "mysql" {
  identifier           = "local-mysql"
  engine               = "mysql"
  engine_version       = "8.0.46"
  instance_class       = "db.t3.micro"
  allocated_storage    = 20
  db_name              = "app"
  username             = "localadmin"
  password             = "local-password"
  parameter_group_name = aws_db_parameter_group.mysql.name
  db_subnet_group_name = aws_db_subnet_group.mysql.name
  skip_final_snapshot  = true

  lifecycle {
    ignore_changes = [password, apply_immediately]
  }
}

resource "aws_rds_cluster" "postgres" {
  cluster_identifier  = "local-aurora"
  engine              = "aurora-postgresql"
  engine_version      = "17.12"
  database_name       = "app"
  master_username     = "localadmin"
  master_password     = "local-password"
  skip_final_snapshot = true

  lifecycle {
    ignore_changes = [master_password]
  }
}

resource "aws_rds_cluster_instance" "writer" {
  identifier         = "local-aurora-writer"
  cluster_identifier = aws_rds_cluster.postgres.id
  instance_class     = "db.t3.medium"
  engine             = aws_rds_cluster.postgres.engine
}

output "postgres_address" {
  value = aws_db_instance.postgres.endpoint
}

output "mysql_address" {
  value = aws_db_instance.mysql.endpoint
}

output "aurora_address" {
  value = "${aws_rds_cluster.postgres.endpoint}:${aws_rds_cluster.postgres.port}"
}

output "aurora_reader_address" {
  value = "${aws_rds_cluster.postgres.reader_endpoint}:${aws_rds_cluster.postgres.port}"
}

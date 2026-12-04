# An ordinary GCP config for Cloud SQL: a PostgreSQL instance for the orders
# service and a MySQL instance for reports, each with a database and a login.
# Nothing in it knows about local-stack, which runs the servers in Docker.

terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
  }
}

variable "project" {
  type    = string
  default = "my-project"
}

provider "google" {
  project = var.project
  region  = "europe-west1"
}

resource "google_sql_database_instance" "orders" {
  name                = "orders-db"
  region              = "europe-west1"
  database_version    = "POSTGRES_16"
  root_password       = "postgres-password-1"
  deletion_protection = false

  settings {
    tier = "db-f1-micro"
  }
}

resource "google_sql_database" "orders" {
  name     = "orders"
  instance = google_sql_database_instance.orders.name
}

resource "google_sql_user" "orders_app" {
  name     = "orders-app"
  instance = google_sql_database_instance.orders.name
  password = "orders-app-password-1"
}

resource "google_sql_database_instance" "reports" {
  name                = "reports-db"
  region              = "europe-west1"
  database_version    = "MYSQL_8_0"
  root_password       = "mysql-password-1"
  deletion_protection = false

  settings {
    tier = "db-f1-micro"
  }
}

resource "google_sql_database" "reports" {
  name     = "reports"
  instance = google_sql_database_instance.reports.name
}

resource "google_sql_user" "reports_app" {
  name     = "reports-app"
  instance = google_sql_database_instance.reports.name
  password = "reports-app-password-1"
}

output "orders_connection_name" {
  value = google_sql_database_instance.orders.connection_name
}

output "orders_address" {
  value = google_sql_database_instance.orders.public_ip_address
}

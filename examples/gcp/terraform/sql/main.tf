# An ordinary GCP config for Cloud SQL: a PostgreSQL instance for the orders
# service and a MySQL instance for reports, each with a database and a login,
# and a Cloud Run job that connects to orders through its socket.
# Nothing in it knows about gcp-local, which runs the servers in Docker.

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
    backup_configuration {
      enabled    = true
      start_time = "03:00"
    }
    database_flags {
      name  = "work_mem"
      value = "8192"
    }
    database_flags {
      name  = "cloudsql.iam_authentication"
      value = "on"
    }
  }
}

resource "google_sql_database_instance" "orders_replica" {
  name                 = "orders-replica"
  region               = "europe-west1"
  database_version     = google_sql_database_instance.orders.database_version
  master_instance_name = google_sql_database_instance.orders.name
  deletion_protection  = false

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
  database_version    = "MYSQL_8_4"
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

# A Cloud Run job that reaches the orders database as Cloud Run apps do:
# through the instance's Unix socket under /cloudsql.
resource "google_cloud_run_v2_job" "orders_check" {
  name                = "orders-check"
  location            = "europe-west1"
  deletion_protection = false

  template {
    template {
      max_retries = 0

      volumes {
        name = "cloudsql"
        cloud_sql_instance {
          instances = [google_sql_database_instance.orders.connection_name]
        }
      }

      containers {
        image   = "postgres:16"
        command = ["psql"]
        args    = ["host=/cloudsql/${google_sql_database_instance.orders.connection_name} user=${google_sql_user.orders_app.name} dbname=${google_sql_database.orders.name}", "-c", "SELECT 1"]

        env {
          name  = "PGPASSWORD"
          value = google_sql_user.orders_app.password
        }

        volume_mounts {
          name       = "cloudsql"
          mount_path = "/cloudsql"
        }
      }
    }
  }
}

output "orders_connection_name" {
  value = google_sql_database_instance.orders.connection_name
}

output "orders_address" {
  value = google_sql_database_instance.orders.public_ip_address
}

resource "google_sql_ssl_cert" "orders_client" {
  common_name = "orders-client"
  instance    = google_sql_database_instance.orders.name
}

resource "google_sql_user" "orders_iam" {
  name     = "orders-dev@example.com"
  instance = google_sql_database_instance.orders.name
  type     = "CLOUD_IAM_USER"
}

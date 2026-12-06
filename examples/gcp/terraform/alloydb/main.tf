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

resource "google_alloydb_cluster" "orders" {
  cluster_id          = "orders"
  location            = "europe-west1"
  database_version    = "POSTGRES_15"
  deletion_policy     = "FORCE"
  deletion_protection = false

  network_config {
    network = "projects/${var.project}/global/networks/default"
  }

  initial_user {
    user     = "orders-admin"
    password = "orders-admin-password-1"
  }

  continuous_backup_config {
    enabled              = true
    recovery_window_days = 7
  }

  automated_backup_policy {
    enabled       = true
    backup_window = "3600s"

    weekly_schedule {
      days_of_week = ["SUNDAY"]

      start_times {
        hours = 3
      }
    }

    quantity_based_retention {
      count = 4
    }
  }

  labels = {
    team = "orders"
  }
}

resource "google_alloydb_instance" "primary" {
  cluster       = google_alloydb_cluster.orders.name
  instance_id   = "orders-primary"
  instance_type = "PRIMARY"

  database_flags = {
    work_mem = "8192"
  }

  machine_config {
    cpu_count = 2
  }
}

resource "google_alloydb_user" "orders_app" {
  cluster        = google_alloydb_cluster.orders.name
  user_id        = "orders-app"
  user_type      = "ALLOYDB_BUILT_IN"
  password       = "orders-app-password-1"
  database_roles = ["alloydbsuperuser"]

  depends_on = [google_alloydb_instance.primary]
}

resource "google_alloydb_user" "iam_app" {
  cluster        = google_alloydb_cluster.orders.name
  user_id        = "orders-iam@example.com"
  user_type      = "ALLOYDB_IAM_USER"
  database_roles = ["alloydbsuperuser"]

  depends_on = [google_alloydb_instance.primary]
}

resource "google_alloydb_instance" "readers" {
  cluster       = google_alloydb_cluster.orders.name
  instance_id   = "orders-readers"
  instance_type = "READ_POOL"

  machine_config {
    cpu_count = 2
  }

  read_pool_config {
    node_count = 2
  }

  depends_on = [google_alloydb_instance.primary]
}

resource "google_alloydb_cluster" "standby" {
  cluster_id          = "orders-standby"
  location            = "europe-west4"
  cluster_type        = "SECONDARY"
  database_version    = "POSTGRES_15"
  deletion_policy     = "FORCE"
  deletion_protection = false

  network_config {
    network = "projects/${var.project}/global/networks/default"
  }

  secondary_config {
    primary_cluster_name = google_alloydb_cluster.orders.name
  }

  depends_on = [google_alloydb_instance.primary]
}

resource "google_alloydb_instance" "standby" {
  cluster       = google_alloydb_cluster.standby.name
  instance_id   = "orders-secondary"
  instance_type = "SECONDARY"

  machine_config {
    cpu_count = 2
  }
}

resource "google_alloydb_backup" "release" {
  backup_id    = "before-release"
  location     = "europe-west1"
  cluster_name = google_alloydb_cluster.orders.name
  description  = "Taken before the release"

  depends_on = [google_alloydb_instance.primary]
}

# Where clients connect: gcp-local reports the host and the port.
output "primary_address" {
  value = google_alloydb_instance.primary.ip_address
}

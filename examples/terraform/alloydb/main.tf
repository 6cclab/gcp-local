# An ordinary GCP config for AlloyDB: a cluster with a primary instance, a
# database user for the orders service, and a backup taken before a release.
# Nothing in it knows about local-stack, which runs the PostgreSQL server in
# Docker and reports its host and port as the instance's ip_address.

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

  labels = {
    team = "orders"
  }
}

resource "google_alloydb_instance" "primary" {
  cluster       = google_alloydb_cluster.orders.name
  instance_id   = "orders-primary"
  instance_type = "PRIMARY"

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

resource "google_alloydb_backup" "release" {
  backup_id    = "before-release"
  location     = "europe-west1"
  cluster_name = google_alloydb_cluster.orders.name
  description  = "Taken before the release"

  depends_on = [google_alloydb_instance.primary]
}

# Where clients connect: local-stack reports the host and the port.
output "primary_address" {
  value = google_alloydb_instance.primary.ip_address
}

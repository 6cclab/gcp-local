# An ordinary GCP config for Cloud Spanner: an instance, a database with its
# tables and an index, and IAM bindings on both. Nothing in it knows about
# gcp-local, which runs Google's Spanner emulator for the data.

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

resource "google_spanner_instance" "main" {
  name         = "main"
  config       = "regional-europe-west1"
  display_name = "Main"
  num_nodes    = 1

  labels = {
    team = "payments"
  }
}

resource "google_spanner_database" "shop" {
  instance = google_spanner_instance.main.name
  name     = "shop"

  ddl = [
    "CREATE TABLE orders (id INT64 NOT NULL, status STRING(20), total INT64) PRIMARY KEY (id)",
    "CREATE INDEX orders_by_status ON orders (status)",
  ]

  deletion_protection = false
}

resource "google_spanner_instance_iam_member" "viewer" {
  instance = google_spanner_instance.main.name
  role     = "roles/spanner.viewer"
  member   = "user:analyst@example.com"
}

resource "google_spanner_database_iam_member" "writer" {
  instance = google_spanner_instance.main.name
  database = google_spanner_database.shop.name
  role     = "roles/spanner.databaseUser"
  member   = "serviceAccount:orders@my-project.iam.gserviceaccount.com"
}

output "database" {
  value = "projects/${var.project}/instances/${google_spanner_instance.main.name}/databases/${google_spanner_database.shop.name}"
}

resource "google_spanner_instance_config" "custom" {
  name         = "custom-nam3"
  display_name = "US East with an optional west replica"
  base_config  = "nam3"

  labels = {
    team = "payments"
  }

  replicas {
    location = "us-west2"
    type     = "READ_ONLY"
  }
}

resource "google_spanner_backup_schedule" "daily" {
  instance           = google_spanner_instance.main.name
  database           = google_spanner_database.shop.name
  name               = "daily"
  retention_duration = "604800s"

  spec {
    cron_spec {
      text = "0 12 * * *"
    }
  }

  full_backup_spec {}
}

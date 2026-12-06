# An ordinary GCP config for Cloud Bigtable: an instance with two clusters, an
# events table with two column families and a garbage-collection rule, app
# profiles for batch and for serving traffic, and read access for an analyst.
# Nothing in it knows about gcp-local, which runs Google's Bigtable
# emulator for the data and implements the instance administration itself.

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

resource "google_bigtable_instance" "orders" {
  name                = "orders-bt"
  deletion_protection = false

  labels = {
    team = "shop"
  }

  cluster {
    cluster_id   = "orders-bt-a"
    zone         = "europe-west1-b"
    num_nodes    = 1
    storage_type = "SSD"
  }

  cluster {
    cluster_id   = "orders-bt-b"
    zone         = "europe-west1-c"
    num_nodes    = 1
    storage_type = "SSD"
  }
}

resource "google_bigtable_table" "events" {
  name          = "events"
  instance_name = google_bigtable_instance.orders.name

  change_stream_retention = "24h0m0s"

  column_family {
    family = "cf1"
  }

  column_family {
    family = "cf2"
  }
}

# Events older than a week are collected.
resource "google_bigtable_gc_policy" "events_cf1" {
  instance_name = google_bigtable_instance.orders.name
  table         = google_bigtable_table.events.name
  column_family = "cf1"

  max_age {
    duration = "168h"
  }
}

# Batch jobs may use any cluster; serving traffic stays on one.
resource "google_bigtable_app_profile" "batch" {
  instance       = google_bigtable_instance.orders.name
  app_profile_id = "batch"
  description    = "Nightly jobs"

  multi_cluster_routing_use_any = true

  standard_isolation {
    priority = "PRIORITY_LOW"
  }
}

resource "google_bigtable_app_profile" "serving" {
  instance       = google_bigtable_instance.orders.name
  app_profile_id = "serving"

  single_cluster_routing {
    cluster_id                 = "orders-bt-a"
    allow_transactional_writes = true
  }

  ignore_warnings = true
}

resource "google_bigtable_instance_iam_member" "analyst" {
  instance = google_bigtable_instance.orders.name
  role     = "roles/bigtable.reader"
  member   = "user:analyst@example.com"
}

resource "google_bigtable_authorized_view" "users" {
  name          = "users"
  instance_name = google_bigtable_instance.orders.name
  table_name    = google_bigtable_table.events.name

  subset_view {
    row_prefixes = [base64encode("user#")]

    family_subsets {
      family_name        = "cf1"
      qualifier_prefixes = [""]
    }
  }
}

resource "google_bigtable_table_iam_member" "reader" {
  instance_name = google_bigtable_instance.orders.name
  table         = google_bigtable_table.events.name
  role          = "roles/bigtable.reader"
  member        = "user:events@example.com"
}

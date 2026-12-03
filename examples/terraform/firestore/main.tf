# An ordinary GCP config for a Firestore database and a function that runs
# when an order is created: nothing in it knows about local-stack.
# `local-stack terraform apply` creates them in the emulator (with Docker).

terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
    archive = {
      source = "hashicorp/archive"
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

resource "google_firestore_database" "default" {
  name            = "(default)"
  location_id     = "eur3"
  type            = "FIRESTORE_NATIVE"
  deletion_policy = "DELETE"
}

# Orders by status, newest total first.
resource "google_firestore_index" "orders_by_status" {
  database   = google_firestore_database.default.name
  collection = "orders"

  fields {
    field_path = "status"
    order      = "ASCENDING"
  }
  fields {
    field_path = "total"
    order      = "DESCENDING"
  }
}

# Sessions expire on their expiresAt field.
resource "google_firestore_field" "session_expiry" {
  database   = google_firestore_database.default.name
  collection = "sessions"
  field      = "expiresAt"

  ttl_config {}
}

resource "google_firestore_document" "settings" {
  database    = google_firestore_database.default.name
  collection  = "config"
  document_id = "settings"
  fields      = jsonencode({ currency = { stringValue = "EUR" }, taxRate = { doubleValue = 0.21 } })
}

# The function's source, zipped and uploaded to a bucket.
data "archive_file" "source" {
  type        = "zip"
  source_dir  = "${path.module}/function"
  output_path = "${path.module}/build/function.zip"
}

resource "google_storage_bucket" "source" {
  name                        = "${var.project}-firestore-functions"
  location                    = "EU"
  uniform_bucket_level_access = true
}

resource "google_storage_bucket_object" "source" {
  name   = "function-${data.archive_file.source.output_md5}.zip"
  bucket = google_storage_bucket.source.name
  source = data.archive_file.source.output_path
}

# Writes a receipt for each new order.
resource "google_cloudfunctions2_function" "on_order_created" {
  name     = "on-order-created"
  location = "europe-west1"

  build_config {
    runtime     = "nodejs22"
    entry_point = "onOrderCreated"
    source {
      storage_source {
        bucket = google_storage_bucket.source.name
        object = google_storage_bucket_object.source.name
      }
    }
  }

  service_config {
    available_memory = "256M"
    timeout_seconds  = 60
  }

  event_trigger {
    event_type   = "google.cloud.firestore.document.v1.created"
    retry_policy = "RETRY_POLICY_DO_NOT_RETRY"
    event_filters {
      attribute = "database"
      value     = google_firestore_database.default.name
    }
    event_filters {
      attribute = "document"
      value     = "orders/{orderId}"
      operator  = "match-path-pattern"
    }
  }
}

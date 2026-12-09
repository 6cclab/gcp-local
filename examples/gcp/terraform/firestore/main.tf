# An ordinary GCP config for a Firestore database, a function that runs when
# an order is created, and an Eventarc trigger that sends every order write to
# a Cloud Run service: nothing in it knows about gcp-local.
# `stackyard gcp terraform apply` creates them in the emulator (with Docker).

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

# The same changes, delivered to a Cloud Run service by an Eventarc trigger:
# any write to an order document, as a protobuf DocumentEventData.
resource "google_service_account" "events" {
  account_id   = "firestore-events"
  display_name = "Delivers Firestore events to the auditor"
}

resource "google_project_iam_member" "events_receive" {
  project = var.project
  role    = "roles/eventarc.eventReceiver"
  member  = "serviceAccount:${google_service_account.events.email}"
}

resource "google_cloud_run_v2_service" "auditor" {
  name                = "auditor"
  location            = "europe-west1"
  deletion_protection = false

  template {
    containers {
      image = "us-docker.pkg.dev/cloudrun/container/hello"
    }
  }
}

resource "google_cloud_run_v2_service_iam_member" "events_invoke" {
  name     = google_cloud_run_v2_service.auditor.name
  location = google_cloud_run_v2_service.auditor.location
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.events.email}"
}

resource "google_eventarc_trigger" "order_written" {
  name            = "order-written"
  location        = "eur3" # a Firestore trigger lives where its database does
  service_account = google_service_account.events.email

  matching_criteria {
    attribute = "type"
    value     = "google.cloud.firestore.document.v1.written"
  }
  matching_criteria {
    attribute = "database"
    value     = google_firestore_database.default.name
  }
  matching_criteria {
    attribute = "namespace"
    value     = "(default)"
  }
  matching_criteria {
    attribute = "document"
    value     = "orders/{orderId}"
    operator  = "match-path-pattern"
  }

  destination {
    cloud_run_service {
      service = google_cloud_run_v2_service.auditor.name
      region  = "europe-west1"
      path    = "/orders"
    }
  }

  depends_on = [google_project_iam_member.events_receive]
}

resource "google_firestore_database" "archive" {
  name            = "archive"
  location_id     = "eur3"
  type            = "FIRESTORE_NATIVE"
  deletion_policy = "DELETE"
}

resource "google_firestore_field" "unindexed_payload" {
  database   = google_firestore_database.archive.name
  collection = "orders"
  field      = "payload"

  index_config {}
}

resource "google_firestore_backup_schedule" "archive_daily" {
  database  = google_firestore_database.archive.name
  retention = "604800s"

  daily_recurrence {}
}

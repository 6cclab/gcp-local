# An ordinary GCP config for Pub/Sub export subscriptions: one topic whose
# messages go to a BigQuery table and to Cloud Storage objects. Nothing in it
# knows about gcp-local. `stackyard gcp terraform apply` provisions it into the
# emulator; BigQuery runs in Docker.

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

resource "google_pubsub_topic" "events" {
  name = "events"
}

resource "google_bigquery_dataset" "export" {
  dataset_id                 = "export"
  location                   = "EU"
  delete_contents_on_destroy = true
}

# write_metadata fills the columns after data.
resource "google_bigquery_table" "events" {
  dataset_id          = google_bigquery_dataset.export.dataset_id
  table_id            = "events"
  deletion_protection = false

  schema = jsonencode([
    { name = "data", type = "STRING", mode = "NULLABLE" },
    { name = "subscription_name", type = "STRING", mode = "NULLABLE" },
    { name = "message_id", type = "STRING", mode = "NULLABLE" },
    { name = "publish_time", type = "TIMESTAMP", mode = "NULLABLE" },
    { name = "attributes", type = "STRING", mode = "NULLABLE" },
  ])
}

resource "google_pubsub_subscription" "to_bigquery" {
  name  = "events-to-bigquery"
  topic = google_pubsub_topic.events.id

  bigquery_config {
    table          = "${var.project}.${google_bigquery_dataset.export.dataset_id}.${google_bigquery_table.events.table_id}"
    write_metadata = true
  }
}

resource "google_storage_bucket" "archive" {
  name          = "${var.project}-events-archive"
  location      = "EUROPE-WEST1"
  force_destroy = true
}

# A file closes at 1000 bytes or 5 minutes, whichever comes first.
resource "google_pubsub_subscription" "to_storage" {
  name  = "events-to-storage"
  topic = google_pubsub_topic.events.id

  cloud_storage_config {
    bucket                   = google_storage_bucket.archive.name
    filename_prefix          = "events/"
    filename_suffix          = ".txt"
    filename_datetime_format = "YYYY-MM-DD/hh_mm_ss"
    max_bytes                = 1000
    max_duration             = "300s"
  }
}

# An ordinary GCP config for Cloud Logging: errors routed to Pub/Sub, audit
# entries archived in Cloud Storage, payments logs kept 90 days in their own
# bucket, health checks excluded, and a log-based metric. Nothing in it
# knows about local-stack, which routes entries as Cloud Logging would.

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

# Errors go to Pub/Sub, for an alerting worker.
resource "google_pubsub_topic" "errors" {
  name = "log-errors"
}

resource "google_pubsub_subscription" "errors_alerts" {
  name  = "log-errors-alerts"
  topic = google_pubsub_topic.errors.id
}

resource "google_logging_project_sink" "errors" {
  name                   = "errors-to-pubsub"
  destination            = "pubsub.googleapis.com/${google_pubsub_topic.errors.id}"
  filter                 = "severity>=ERROR"
  unique_writer_identity = true
}

resource "google_pubsub_topic_iam_member" "errors_sink_publishes" {
  topic  = google_pubsub_topic.errors.id
  role   = "roles/pubsub.publisher"
  member = google_logging_project_sink.errors.writer_identity
}

# Audit entries are archived in Cloud Storage.
resource "google_storage_bucket" "archive" {
  name          = "${var.project}-log-archive"
  location      = "EU"
  force_destroy = true
}

resource "google_logging_project_sink" "audit" {
  name                   = "audit-archive"
  destination            = "storage.googleapis.com/${google_storage_bucket.archive.name}"
  filter                 = "log_id(\"audit\")"
  unique_writer_identity = true
}

resource "google_storage_bucket_iam_member" "audit_sink_writes" {
  bucket = google_storage_bucket.archive.name
  role   = "roles/storage.objectCreator"
  member = google_logging_project_sink.audit.writer_identity
}

# Payments logs are kept longer, in their own bucket, without debug noise.
resource "google_logging_project_bucket_config" "payments" {
  project        = var.project
  location       = "europe-west1"
  bucket_id      = "payments"
  retention_days = 90
  description    = "Payments service logs"
}

resource "google_logging_project_sink" "payments" {
  name        = "payments"
  destination = "logging.googleapis.com/${google_logging_project_bucket_config.payments.id}"
  filter      = "labels.team=\"payments\""

  exclusions {
    name   = "debug"
    filter = "severity<=DEBUG"
  }
}

resource "google_logging_log_view" "payments_errors" {
  name   = "errors"
  bucket = google_logging_project_bucket_config.payments.id
  filter = "severity>=ERROR"
}

# Everything else is kept two weeks.
resource "google_logging_project_bucket_config" "default" {
  project        = var.project
  location       = "global"
  bucket_id      = "_Default"
  retention_days = 14
}

resource "google_logging_project_exclusion" "health_checks" {
  name        = "health-checks"
  description = "Load balancer health checks"
  filter      = "httpRequest.requestUrl=\"/healthz\""
}

resource "google_logging_metric" "payment_errors" {
  name   = "payment-errors"
  filter = "labels.team=\"payments\" AND severity>=ERROR"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    labels {
      key        = "reason"
      value_type = "STRING"
    }
  }

  label_extractors = {
    reason = "EXTRACT(jsonPayload.reason)"
  }
}

output "errors_writer" {
  value = google_logging_project_sink.errors.writer_identity
}

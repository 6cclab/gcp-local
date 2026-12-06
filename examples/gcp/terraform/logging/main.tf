# An ordinary GCP config for Cloud Logging: errors routed to Pub/Sub, audit
# entries archived in Cloud Storage, payments logs kept 90 days in their own
# bucket, health checks excluded, and a log-based metric. Nothing in it
# knows about gcp-local, which routes entries as Cloud Logging would.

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
  project          = var.project
  location         = "europe-west1"
  bucket_id        = "payments"
  enable_analytics = true
  retention_days   = 90
  description      = "Payments service logs"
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

variable "organization_id" {
  type    = string
  default = "123456789012"
}

resource "google_folder" "services" {
  display_name        = "Logged services"
  parent              = "organizations/${var.organization_id}"
  deletion_protection = false
}

resource "google_logging_folder_exclusion" "health_checks" {
  folder      = google_folder.services.name
  name        = "folder-health-checks"
  description = "Health checks in the folder's own logs"
  filter      = "httpRequest.requestUrl=\"/healthz\""
}

resource "google_project" "archive" {
  project_id      = "logging-central"
  name            = "Central logs"
  folder_id       = google_folder.services.name
  deletion_policy = "DELETE"
}

resource "google_logging_project_bucket_config" "central" {
  project        = google_project.archive.project_id
  location       = "global"
  bucket_id      = "central"
  retention_days = 30
}

resource "google_logging_project_sink" "central" {
  name                   = "central-errors"
  destination            = "logging.googleapis.com/${google_logging_project_bucket_config.central.id}"
  filter                 = "severity>=ERROR"
  unique_writer_identity = true
}

resource "google_project_iam_member" "central_writer" {
  project = google_project.archive.project_id
  role    = "roles/logging.bucketWriter"
  member  = google_logging_project_sink.central.writer_identity
}

resource "google_logging_organization_sink" "central" {
  org_id           = var.organization_id
  name             = "organization-audit"
  destination      = "logging.googleapis.com/${google_logging_project_bucket_config.central.id}"
  include_children = true
  filter           = "log_id(\"cloudaudit.googleapis.com/activity\")"
}

resource "google_project_iam_member" "organization_writer" {
  project = google_project.archive.project_id
  role    = "roles/logging.bucketWriter"
  member  = google_logging_organization_sink.central.writer_identity
}

resource "google_logging_linked_dataset" "payments" {
  bucket      = google_logging_project_bucket_config.payments.id
  link_id     = "payments_logs"
  description = "Analytics over the payments log bucket"
}

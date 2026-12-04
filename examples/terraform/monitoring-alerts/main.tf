# An ordinary GCP config for Cloud Monitoring alerting: an alert policy on a
# custom metric that notifies a Pub/Sub topic and a webhook, an uptime check
# on an HTTP endpoint, and an alert policy that fires when the check fails.
# Nothing in it knows about gcp-local, which judges the policies against the
# time series it holds, opens and closes incidents, notifies the channels and
# runs the uptime check.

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

# Where the webhook channel posts. Locally, this is gcp-local's Cloud Storage
# upload URL, so each notification leaves an object behind; in Google Cloud it
# would be your chat or paging service's URL.
variable "webhook_url" {
  type    = string
  default = "http://localhost:9001/upload/storage/v1/b/my-project-incidents/o?uploadType=media&name=incident.json"
}

# What the uptime check calls: a host, port and path that answer 200.
variable "check_host" {
  type    = string
  default = "localhost"
}

variable "check_path" {
  type    = string
  default = "/"
}

variable "check_port" {
  type    = number
  default = 9015
}

provider "google" {
  project = var.project
  region  = "europe-west1"
}

resource "google_pubsub_topic" "alerts" {
  name = "alerts"
}

resource "google_pubsub_subscription" "alerts" {
  name  = "alerts-worker"
  topic = google_pubsub_topic.alerts.id
}

resource "google_storage_bucket" "incidents" {
  name          = "${var.project}-incidents"
  location      = "EU"
  force_destroy = true
}

resource "google_monitoring_notification_channel" "pubsub" {
  display_name = "Alerts topic"
  type         = "pubsub"
  labels = {
    topic = google_pubsub_topic.alerts.id
  }
}

resource "google_monitoring_notification_channel" "webhook" {
  display_name = "Incident webhook"
  type         = "webhook_tokenauth"
  labels = {
    url = var.webhook_url
  }
}

resource "google_monitoring_alert_policy" "backlog" {
  display_name = "Order backlog"
  combiner     = "OR"

  conditions {
    display_name = "More than 100 orders waiting"
    condition_threshold {
      filter          = "metric.type=\"custom.googleapis.com/orders/backlog\" AND resource.type=\"global\""
      comparison      = "COMPARISON_GT"
      threshold_value = 100
      duration        = "0s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MAX"
      }
    }
  }

  notification_channels = [
    google_monitoring_notification_channel.pubsub.name,
    google_monitoring_notification_channel.webhook.name,
  ]

  documentation {
    content   = "The workers aren't keeping up. Scale them up."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_uptime_check_config" "self" {
  display_name = "Health endpoint"
  timeout      = "10s"
  period       = "60s"

  http_check {
    path         = var.check_path
    port         = var.check_port
    use_ssl      = false
    validate_ssl = false
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project
      host       = var.check_host
    }
  }
}

resource "google_monitoring_alert_policy" "health_failing" {
  display_name = "Health endpoint is down"
  combiner     = "OR"

  conditions {
    display_name = "The check is failing"
    condition_threshold {
      filter          = "metric.type=\"monitoring.googleapis.com/uptime_check/check_passed\" AND metric.label.check_id=\"${google_monitoring_uptime_check_config.self.uptime_check_id}\""
      comparison      = "COMPARISON_LT"
      threshold_value = 1
      duration        = "0s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MIN"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.pubsub.name]
}

output "backlog_alert" {
  value = google_monitoring_alert_policy.backlog.name
}

output "uptime_check_id" {
  value = google_monitoring_uptime_check_config.self.uptime_check_id
}

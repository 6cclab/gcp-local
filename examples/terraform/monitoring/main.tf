# An ordinary GCP config for Cloud Monitoring: a custom metric with an alert
# on it, an alert on a log-based metric, notification channels, an uptime
# check, a group, a service with an SLO, and a dashboard. Nothing in it knows
# about local-stack.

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

# The order queue's depth, written by the workers.
resource "google_monitoring_metric_descriptor" "queue_depth" {
  type         = "custom.googleapis.com/orders/queue_depth"
  display_name = "Order queue depth"
  description  = "Orders waiting to be processed."
  metric_kind  = "GAUGE"
  value_type   = "INT64"
  unit         = "1"

  labels {
    key         = "queue"
    value_type  = "STRING"
    description = "The queue's name."
  }
}

# Checkout errors, counted from the logs.
resource "google_logging_metric" "checkout_errors" {
  name   = "checkout-errors"
  filter = "logName=\"projects/${var.project}/logs/checkout\" AND severity>=ERROR"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
  }
}

resource "google_monitoring_notification_channel" "oncall" {
  display_name = "Orders on call"
  type         = "email"
  labels = {
    email_address = "orders-oncall@example.com"
  }
}

resource "google_monitoring_notification_channel" "chatops" {
  display_name = "Orders chat"
  type         = "webhook_tokenauth"
  labels = {
    url = "https://chat.example.com/hooks/orders"
  }
}

resource "google_monitoring_alert_policy" "queue_backlog" {
  display_name = "Order queue backlog"
  combiner     = "OR"
  severity     = "WARNING"

  conditions {
    display_name = "More than 100 orders waiting for 5 minutes"
    condition_threshold {
      filter          = "metric.type=\"${google_monitoring_metric_descriptor.queue_depth.type}\" AND resource.type=\"global\""
      comparison      = "COMPARISON_GT"
      threshold_value = 100
      duration        = "300s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MAX"
      }
    }
  }

  notification_channels = [
    google_monitoring_notification_channel.oncall.name,
    google_monitoring_notification_channel.chatops.name,
  ]

  documentation {
    content   = "The workers aren't keeping up. Check the worker logs and scale them up."
    mime_type = "text/markdown"
  }

  user_labels = {
    team = "orders"
  }
}

resource "google_monitoring_alert_policy" "checkout_errors" {
  display_name = "Checkout errors"
  combiner     = "OR"

  conditions {
    display_name = "Any checkout error"
    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.checkout_errors.name}\" AND resource.type=\"global\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.oncall.name]
}

resource "google_monitoring_uptime_check_config" "shop" {
  display_name = "Shop home page"
  timeout      = "10s"
  period       = "60s"

  http_check {
    path    = "/"
    port    = 443
    use_ssl = true
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project
      host       = "shop.example.com"
    }
  }

  content_matchers {
    content = "Welcome"
  }
}

resource "google_monitoring_group" "workers" {
  display_name = "Order workers"
  filter       = "resource.type = \"generic_node\" AND resource.labels.namespace = \"orders\""
}

resource "google_monitoring_custom_service" "checkout" {
  service_id   = "checkout"
  display_name = "Checkout"
}

resource "google_monitoring_slo" "checkout_availability" {
  service      = google_monitoring_custom_service.checkout.service_id
  slo_id       = "availability"
  display_name = "99% of checkouts succeed"

  goal                = 0.99
  rolling_period_days = 28

  request_based_sli {
    good_total_ratio {
      good_service_filter  = "metric.type=\"custom.googleapis.com/checkout/requests\" AND metric.labels.result=\"ok\""
      total_service_filter = "metric.type=\"custom.googleapis.com/checkout/requests\""
    }
  }
}

resource "google_monitoring_dashboard" "orders" {
  dashboard_json = jsonencode({
    displayName = "Orders"
    mosaicLayout = {
      columns = 12
      tiles = [{
        width  = 6
        height = 4
        widget = {
          title = "Queue depth"
          xyChart = {
            dataSets = [{
              plotType = "LINE"
              timeSeriesQuery = {
                timeSeriesFilter = {
                  filter = "metric.type=\"custom.googleapis.com/orders/queue_depth\""
                  aggregation = {
                    alignmentPeriod  = "60s"
                    perSeriesAligner = "ALIGN_MAX"
                  }
                }
              }
            }]
          }
        }
      }]
    }
  })
}

output "queue_alert" {
  value = google_monitoring_alert_policy.queue_backlog.name
}

output "uptime_check_id" {
  value = google_monitoring_uptime_check_config.shop.uptime_check_id
}

resource "google_monitoring_alert_policy" "checkout_burn_rate" {
  display_name = "Checkout error budget burn"
  combiner     = "OR"

  conditions {
    display_name = "Checkout error budget burns twice as fast"
    condition_threshold {
      filter          = format("select_slo_burn_rate(%q, %q)", google_monitoring_slo.checkout_availability.name, "3600s")
      comparison      = "COMPARISON_GT"
      threshold_value = 2
      duration        = "0s"
    }
  }

  notification_channels = [google_monitoring_notification_channel.oncall.name]
}

resource "google_monitoring_alert_policy" "queue_depth_promql" {
  display_name = "Queue backlog using PromQL"
  combiner     = "OR"

  conditions {
    display_name = "Queue depth above 50"
    condition_prometheus_query_language {
      query               = "custom_googleapis_com:orders_queue_depth > 50"
      duration            = "60s"
      evaluation_interval = "60s"
    }
  }
}

resource "google_monitoring_monitored_project" "warehouse" {
  metrics_scope = format("locations/global/metricsScopes/%s", var.project)
  name          = "warehouse"
}

# An ordinary GCP config for BigQuery: a dataset, a partitioned table, a view
# on it, IAM on the dataset and the table, and a log sink that writes the
# app's logs into the dataset. Nothing in it knows about
# gcp-local, which runs goccy/bigquery-emulator for the data and queries.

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

resource "google_bigquery_dataset" "analytics" {
  dataset_id                  = "analytics"
  friendly_name               = "Analytics"
  description                 = "Orders, for reporting"
  location                    = "EU"
  default_table_expiration_ms = 7776000000 # 90 days
  delete_contents_on_destroy  = true

  labels = {
    team = "data"
  }
}

resource "google_bigquery_table" "orders" {
  dataset_id          = google_bigquery_dataset.analytics.dataset_id
  table_id            = "orders"
  description         = "One row per order"
  deletion_protection = false

  time_partitioning {
    type  = "DAY"
    field = "ordered_at"
  }

  schema = jsonencode([
    { name = "id", type = "INTEGER", mode = "REQUIRED" },
    { name = "customer", type = "STRING", mode = "NULLABLE" },
    { name = "total", type = "NUMERIC", mode = "NULLABLE" },
    { name = "ordered_at", type = "TIMESTAMP", mode = "NULLABLE" },
  ])
}

resource "google_bigquery_table" "big_orders" {
  dataset_id          = google_bigquery_dataset.analytics.dataset_id
  table_id            = "big_orders"
  deletion_protection = false

  view {
    query          = "SELECT id, customer, total FROM `${var.project}.analytics.orders` WHERE total >= 100"
    use_legacy_sql = false
  }

  # The view's query names the table, which Terraform can't see.
  depends_on = [google_bigquery_table.orders]
}

resource "google_bigquery_dataset_iam_member" "analysts" {
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  role       = "roles/bigquery.dataViewer"
  member     = "group:analysts@example.com"
}

resource "google_bigquery_table_iam_member" "finance" {
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  table_id   = google_bigquery_table.orders.table_id
  role       = "roles/bigquery.dataViewer"
  member     = "user:finance@example.com"
}

# The app's logs, a table per log, partitioned by day.
resource "google_logging_project_sink" "app_logs" {
  name                   = "app-logs"
  destination            = "bigquery.googleapis.com/projects/${var.project}/datasets/${google_bigquery_dataset.analytics.dataset_id}"
  filter                 = "log_id(\"orders-app\")"
  unique_writer_identity = true

  bigquery_options {
    use_partitioned_tables = true
  }
}

resource "google_bigquery_dataset_iam_member" "log_writer" {
  dataset_id = google_bigquery_dataset.analytics.dataset_id
  role       = "roles/bigquery.dataEditor"
  member     = google_logging_project_sink.app_logs.writer_identity
}

data "google_bigquery_default_service_account" "bq" {}

output "dataset" {
  value = google_bigquery_dataset.analytics.self_link
}

output "view" {
  value = google_bigquery_table.big_orders.id
}

output "service_account" {
  value = data.google_bigquery_default_service_account.bq.email
}

resource "google_bigquery_routine" "double_order_id" {
  dataset_id      = google_bigquery_dataset.analytics.dataset_id
  routine_id      = "double_order_id"
  routine_type    = "SCALAR_FUNCTION"
  language        = "SQL"
  definition_body = "order_id * 2"
  return_type     = jsonencode({ typeKind = "INT64" })

  arguments {
    name      = "order_id"
    data_type = jsonencode({ typeKind = "INT64" })
  }
}

resource "google_bigquery_row_access_policy" "nonnegative_orders" {
  dataset_id       = google_bigquery_dataset.analytics.dataset_id
  table_id         = google_bigquery_table.orders.table_id
  policy_id        = "nonnegative_orders"
  filter_predicate = "id >= 0"
  grantees         = ["allAuthenticatedUsers"]
}

resource "google_bigquery_data_transfer_config" "daily_orders" {
  location               = google_bigquery_dataset.analytics.location
  display_name           = "Daily orders"
  data_source_id         = "scheduled_query"
  destination_dataset_id = google_bigquery_dataset.analytics.dataset_id
  schedule               = "every day 00:00"

  params = {
    query                           = "SELECT id, customer FROM `${var.project}.analytics.orders`"
    destination_table_name_template = "daily_orders_{run_date}"
    write_disposition               = "WRITE_TRUNCATE"
  }
}

resource "google_bigquery_reservation" "reporting" {
  name          = "reporting"
  location      = "EU"
  edition       = "ENTERPRISE"
  slot_capacity = 0
}

resource "google_bigquery_connection" "cloud_resource" {
  connection_id = "reports"
  location      = "EU"
  friendly_name = "Reports"

  cloud_resource {}
}

output "transfer_config" {
  value = google_bigquery_data_transfer_config.daily_orders.name
}

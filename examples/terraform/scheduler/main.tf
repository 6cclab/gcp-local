# An ordinary GCP config for Cloud Scheduler: a nightly job that publishes
# to Pub/Sub, an hourly job that calls an HTTP endpoint with an OIDC token
# and retries, and a paused job. Nothing in it knows about local-stack,
# which runs each job on its schedule, in its time zone.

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

# Where the hourly job posts. Locally, this is local-stack's Cloud Storage
# upload URL, so each run leaves an object behind; in Google Cloud it would
# be your service's URL.
variable "report_url" {
  type    = string
  default = "http://localhost:9001/upload/storage/v1/b/my-project-reports/o?uploadType=media&name=hourly.json"
}

provider "google" {
  project = var.project
  region  = "europe-west1"
}

resource "google_pubsub_topic" "maintenance" {
  name = "maintenance"
}

resource "google_pubsub_subscription" "maintenance_worker" {
  name  = "maintenance-worker"
  topic = google_pubsub_topic.maintenance.id
}

resource "google_service_account" "scheduler" {
  account_id   = "scheduler-invoker"
  display_name = "Calls the reporting endpoint"
}

resource "google_storage_bucket" "reports" {
  name          = "${var.project}-reports"
  location      = "EU"
  force_destroy = true
}

resource "google_cloud_scheduler_job" "nightly_maintenance" {
  name        = "nightly-maintenance"
  description = "Asks the workers to vacuum the database"
  schedule    = "0 3 * * *"
  time_zone   = "Europe/Lisbon"
  region      = "europe-west1"

  pubsub_target {
    topic_name = google_pubsub_topic.maintenance.id
    data       = base64encode("{\"task\":\"vacuum\"}")
    attributes = {
      kind = "maintenance"
    }
  }
}

resource "google_cloud_scheduler_job" "hourly_report" {
  name             = "hourly-report"
  schedule         = "0 * * * *"
  region           = "europe-west1"
  attempt_deadline = "320s"

  retry_config {
    retry_count          = 3
    min_backoff_duration = "10s"
    max_backoff_duration = "300s"
    max_doublings        = 2
  }

  http_target {
    http_method = "POST"
    uri         = var.report_url
    body        = base64encode("{\"report\":\"hourly\"}")
    headers = {
      "Content-Type" = "application/json"
    }

    oidc_token {
      service_account_email = google_service_account.scheduler.email
    }
  }
}

resource "google_cloud_scheduler_job" "quarterly_cleanup" {
  name     = "quarterly-cleanup"
  schedule = "0 4 1 */3 *"
  region   = "europe-west1"
  paused   = true

  pubsub_target {
    topic_name = google_pubsub_topic.maintenance.id
    data       = base64encode("cleanup")
  }
}

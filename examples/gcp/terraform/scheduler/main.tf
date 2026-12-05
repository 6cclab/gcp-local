# An ordinary GCP config for Cloud Scheduler: a nightly job that publishes
# to Pub/Sub, an hourly job that calls an HTTP endpoint with an OIDC token
# and retries, a paused job, and a job on the App Engine cron.yaml schedule
# syntax. Nothing in it knows about gcp-local, which runs each job on its
# schedule, in its time zone, and signs the OIDC tokens: the gateway serves
# the public key that verifies them at /oauth2/v3/certs.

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

# Where the hourly job posts. Locally, this is gcp-local's Cloud Storage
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

# Cloud Scheduler also reads the App Engine cron.yaml syntax: the Nth weekday
# of a month, a window inside a day, and so on.
resource "google_cloud_scheduler_job" "second_monday" {
  name      = "second-monday-review"
  schedule  = "2nd monday of month 09:00"
  time_zone = "Europe/Lisbon"
  region    = "europe-west1"

  http_target {
    http_method = "POST"
    uri         = var.report_url

    oidc_token {
      service_account_email = google_service_account.scheduler.email
      audience              = "https://reports.example.com"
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

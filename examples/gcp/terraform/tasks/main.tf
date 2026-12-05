# An ordinary GCP config for a Cloud Tasks queue: rate limits, a retry
# policy, logging, and a service account allowed to add tasks. Nothing in it
# knows about gcp-local. gcp-local delivers each task to its URL, so a
# task for a Cloud Run service, a function, or any app on your machine
# reaches it with Cloud Tasks' headers, rate limits and retries.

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

resource "google_service_account" "enqueuer" {
  account_id   = "task-enqueuer"
  display_name = "Adds tasks to the email queue"
}

resource "google_cloud_tasks_queue" "emails" {
  name     = "emails"
  location = "europe-west1"

  rate_limits {
    max_dispatches_per_second = 5
    max_concurrent_dispatches = 10
  }

  retry_config {
    max_attempts       = 5
    min_backoff        = "1s"
    max_backoff        = "60s"
    max_doublings      = 3
    max_retry_duration = "3600s"
  }

  stackdriver_logging_config {
    sampling_ratio = 0.5
  }
}

# A queue that logs every attempt to Cloud Logging
# (cloudtasks.googleapis.com/task_operations_log).
resource "google_cloud_tasks_queue" "audit" {
  name     = "audit"
  location = "europe-west1"

  stackdriver_logging_config {
    sampling_ratio = 1
  }
}

resource "google_cloud_tasks_queue_iam_member" "enqueuer" {
  name     = google_cloud_tasks_queue.emails.name
  location = google_cloud_tasks_queue.emails.location
  role     = "roles/cloudtasks.enqueuer"
  member   = "serviceAccount:${google_service_account.enqueuer.email}"
}

# Where the example's check sends a task: gcp-local's own Cloud Storage,
# so a delivered task becomes an object.
resource "google_storage_bucket" "outbox" {
  name          = "${var.project}-outbox"
  location      = "EU"
  force_destroy = true
}

output "queue" {
  value = google_cloud_tasks_queue.emails.id
}

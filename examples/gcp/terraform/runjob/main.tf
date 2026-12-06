# An ordinary GCP config for a Cloud Run job: two tasks that each process
# their share of the work, with a secret, retries and a timeout, and a
# service account allowed to run it. Nothing in it knows about gcp-local.
#
# Run it with gcloud, or locally:
#
#   curl -X POST http://localhost:9006/v2/projects/my-project/locations/europe-west1/jobs/nightly-report:run
#
# Each task's output is on the dashboard, under Cloud Run jobs.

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

resource "google_secret_manager_secret" "report_token" {
  secret_id = "report-token"
  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "report_token" {
  secret      = google_secret_manager_secret.report_token.id
  secret_data = "local-token"
}

resource "google_cloud_run_v2_job" "nightly_report" {
  run_execution_token = "initial"
  name                = "nightly-report"
  location            = "europe-west1"
  deletion_protection = false

  template {
    task_count  = 2
    parallelism = 2

    template {
      max_retries = 1
      timeout     = "300s"

      volumes {
        name = "scratch"
        empty_dir {
          medium = "MEMORY"
        }
      }

      containers {
        name = "report"
        volume_mounts {
          name       = "scratch"
          mount_path = "/scratch"
        }
        image   = "alpine:3.20"
        command = ["sh", "-c"]
        args    = ["echo \"task $CLOUD_RUN_TASK_INDEX of $CLOUD_RUN_TASK_COUNT for $REGION\"; test -n \"$TOKEN\" && touch /scratch/report"]

        env {
          name  = "REGION"
          value = "eu"
        }
        env {
          name = "TOKEN"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.report_token.secret_id
              version = "latest"
            }
          }
        }
      }

      containers {
        name    = "helper"
        image   = "alpine:3.20"
        command = ["sleep", "3600"]
        volume_mounts {
          name       = "scratch"
          mount_path = "/scratch"
        }
      }
    }
  }

  depends_on = [google_secret_manager_secret_version.report_token]
}

resource "google_service_account" "scheduler" {
  account_id   = "report-runner"
  display_name = "Runs the nightly report"
}

resource "google_cloud_run_v2_job_iam_member" "scheduler_runs_report" {
  name     = google_cloud_run_v2_job.nightly_report.name
  location = google_cloud_run_v2_job.nightly_report.location
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.scheduler.email}"
}

# An ordinary GCP config for an app's identity, secrets and permissions:
# nothing in it knows about gcp-local. `stackyard gcp terraform apply`
# provisions it into the emulator.

terraform {
  required_providers {
    google-beta = {
      source = "hashicorp/google-beta"
    }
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

provider "google-beta" {
  project = var.project
  region  = "europe-west1"
}

# The APIs the app uses.
resource "google_project_service" "secretmanager" {
  service = "secretmanager.googleapis.com"
}

resource "google_project_service" "iam" {
  service            = "iam.googleapis.com"
  disable_on_destroy = true
}

# The app's identity, and a key for running it outside Google Cloud.
resource "google_service_account" "app" {
  account_id   = "app-runner"
  display_name = "App runner"
  description  = "Runs the web app"
}

resource "google_service_account_key" "app" {
  service_account_id = google_service_account.app.name
}

# Developers can act as the app's service account.
resource "google_service_account_iam_member" "dev_acts_as_app" {
  service_account_id = google_service_account.app.name
  role               = "roles/iam.serviceAccountUser"
  member             = "user:dev@example.com"
}

# A project-wide role.
resource "google_project_iam_member" "app_logs" {
  project = var.project
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.app.email}"
}

# A secret the app reads.
resource "google_secret_manager_secret" "db_password" {
  secret_id = "db-password"

  replication {
    auto {}
  }

  labels = {
    team = "web"
  }
}

resource "google_secret_manager_secret_version" "db_password" {
  secret      = google_secret_manager_secret.db_password.id
  secret_data = "change-me"
}

resource "google_secret_manager_secret_iam_member" "app_reads_db_password" {
  secret_id = google_secret_manager_secret.db_password.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.app.email}"
}

# A bucket and a topic the app writes to.
resource "google_storage_bucket" "uploads" {
  name                        = "${var.project}-uploads"
  location                    = "EU"
  uniform_bucket_level_access = true
}

resource "google_storage_bucket_iam_member" "app_writes_uploads" {
  bucket = google_storage_bucket.uploads.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.app.email}"
}

resource "google_pubsub_topic" "events" {
  name = "app-events"
}

resource "google_pubsub_topic_iam_member" "app_publishes_events" {
  topic  = google_pubsub_topic.events.id
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${google_service_account.app.email}"
}

output "app_email" {
  value = google_service_account.app.email
}

resource "google_project_service" "run" {
  service            = "run.googleapis.com"
  disable_on_destroy = false
}

resource "google_service_usage_consumer_quota_override" "requests" {
  provider       = google-beta
  project        = var.project
  service        = "servicemanagement.googleapis.com"
  metric         = urlencode("servicemanagement.googleapis.com/default_requests")
  limit          = urlencode("/min/project")
  override_value = "95"
  force          = true
}

output "consumer_quota_override_id" {
  value = google_service_usage_consumer_quota_override.requests.id
}

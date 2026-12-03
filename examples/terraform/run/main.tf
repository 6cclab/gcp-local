# An ordinary GCP config for a Cloud Run service: nothing in it knows about
# local-stack. `local-stack terraform apply` deploys it into the emulator
# (with Docker).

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

resource "google_service_account" "web" {
  account_id   = "web-runner"
  display_name = "Runs the web service"
}

resource "google_secret_manager_secret" "api_key" {
  secret_id = "api-key"
  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "api_key" {
  secret      = google_secret_manager_secret.api_key.id
  secret_data = "local-api-key"
}

resource "google_secret_manager_secret_iam_member" "web_reads_api_key" {
  secret_id = google_secret_manager_secret.api_key.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.web.email}"
}

resource "google_cloud_run_v2_service" "web" {
  name                = "web"
  location            = "europe-west1"
  deletion_protection = false
  ingress             = "INGRESS_TRAFFIC_ALL"

  template {
    service_account = google_service_account.web.email

    scaling {
      max_instance_count = 2
    }

    containers {
      image = "us-docker.pkg.dev/cloudrun/container/hello"

      env {
        name  = "APP_ENV"
        value = "local"
      }
      env {
        name = "API_KEY"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.api_key.secret_id
            version = "latest"
          }
        }
      }

      resources {
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
      }
    }
  }

  depends_on = [
    google_secret_manager_secret_version.api_key,
    google_secret_manager_secret_iam_member.web_reads_api_key,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "public" {
  name     = google_cloud_run_v2_service.web.name
  location = google_cloud_run_v2_service.web.location
  role     = "roles/run.invoker"
  member   = "allUsers"
}

output "web_url" {
  value = google_cloud_run_v2_service.web.uri
}

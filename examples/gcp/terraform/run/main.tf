# An ordinary GCP config for a Cloud Run service: nothing in it knows about
# gcp-local. `stackyard gcp terraform apply` deploys it into the emulator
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

variable "revision" {
  type    = string
  default = "web-initial"
}

variable "previous_revision" {
  type    = string
  default = null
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
    revision                         = var.revision
    service_account                  = google_service_account.web.email
    max_instance_request_concurrency = 2

    scaling {
      min_instance_count = 1
      max_instance_count = 2
    }

    containers {
      name       = "app"
      image      = "us-docker.pkg.dev/cloudrun/container/hello"
      depends_on = ["sidecar"]

      ports {
        name           = "http1"
        container_port = 8080
      }

      startup_probe {
        period_seconds    = 1
        failure_threshold = 10
        tcp_socket {
          port = 8080
        }
      }

      liveness_probe {
        period_seconds = 10
        http_get {
          path = "/"
          port = 8080
        }
      }

      volume_mounts {
        name       = "scratch"
        mount_path = "/scratch"
      }

      env {
        name  = "DEPLOYMENT"
        value = var.revision
      }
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

    containers {
      name    = "sidecar"
      image   = "alpine:3.20"
      command = ["sleep"]
      args    = ["infinity"]
    }

    volumes {
      name = "scratch"
      empty_dir {
        medium     = "MEMORY"
        size_limit = "16Mi"
      }
    }
  }

  traffic {
    type    = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
    percent = var.previous_revision == null ? 100 : 50
    tag     = var.previous_revision == null ? "preview" : null
  }

  dynamic "traffic" {
    for_each = var.previous_revision == null ? [] : [var.previous_revision]
    content {
      type     = "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION"
      revision = traffic.value
      percent  = 50
      tag      = "preview"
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

resource "google_cloud_run_domain_mapping" "web" {
  location = google_cloud_run_v2_service.web.location
  name     = "web.example.com"

  metadata {
    namespace = var.project
  }

  spec {
    route_name = google_cloud_run_v2_service.web.name
  }
}

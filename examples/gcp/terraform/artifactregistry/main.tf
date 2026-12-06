# An ordinary GCP config for Artifact Registry: Docker repositories (one
# with immutable tags), remote and virtual Docker, npm and generic
# repositories, and read access for a service account.
#
# Locally, push to localhost:9012/PROJECT/REPOSITORY/IMAGE:
#
#   docker tag my-app localhost:9012/my-project/containers/my-app:1
#   docker push localhost:9012/my-project/containers/my-app:1
#
# A Cloud Run service in gcp-local whose image is
# europe-west1-docker.pkg.dev/my-project/containers/my-app:1 then runs it.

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

resource "google_artifact_registry_repository" "containers" {
  repository_id = "containers"
  location      = "europe-west1"
  format        = "DOCKER"
  description   = "Application images"

  labels = {
    team = "platform"
  }

  cleanup_policy_dry_run = true

  cleanup_policies {
    id     = "delete-old-untagged"
    action = "DELETE"
    condition {
      tag_state             = "UNTAGGED"
      package_name_prefixes = ["app"]
      older_than            = "2592000s"
    }
  }

  cleanup_policies {
    id     = "keep-recent"
    action = "KEEP"
    most_recent_versions {
      keep_count = 10
    }
  }
}

resource "google_artifact_registry_repository" "releases" {
  repository_id = "releases"
  location      = "europe-west1"
  format        = "DOCKER"

  docker_config {
    immutable_tags = true
  }
}

resource "google_artifact_registry_repository" "npm" {
  repository_id = "npm"
  location      = "europe-west1"
  format        = "NPM"
}

resource "google_artifact_registry_repository" "dockerhub" {
  repository_id = "dockerhub"
  location      = "europe-west1"
  format        = "DOCKER"
  mode          = "REMOTE_REPOSITORY"

  remote_repository_config {
    description = "Docker Hub"
    docker_repository {
      public_repository = "DOCKER_HUB"
    }
  }
}

resource "google_artifact_registry_repository" "custom_docker" {
  repository_id = "custom-docker"
  location      = "europe-west1"
  format        = "DOCKER"
  mode          = "REMOTE_REPOSITORY"

  remote_repository_config {
    disable_upstream_validation = true
    docker_repository {
      custom_repository {
        uri = "https://registry.example.com"
      }
    }
  }
}

resource "google_artifact_registry_repository" "virtual_docker" {
  repository_id = "virtual-docker"
  location      = "europe-west1"
  format        = "DOCKER"
  mode          = "VIRTUAL_REPOSITORY"

  virtual_repository_config {
    upstream_policies {
      id         = "local"
      repository = google_artifact_registry_repository.containers.id
      priority   = 100
    }
    upstream_policies {
      id         = "custom"
      repository = google_artifact_registry_repository.custom_docker.id
      priority   = 10
    }
  }
}

resource "google_artifact_registry_repository" "generic" {
  repository_id = "generic"
  location      = "europe-west1"
  format        = "GENERIC"
}

resource "google_service_account" "deployer" {
  account_id   = "image-reader"
  display_name = "Pulls application images"
}

resource "google_artifact_registry_repository_iam_member" "deployer_reads" {
  repository = google_artifact_registry_repository.containers.name
  location   = google_artifact_registry_repository.containers.location
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${google_service_account.deployer.email}"
}

output "containers_registry" {
  value = google_artifact_registry_repository.containers.registry_uri
}

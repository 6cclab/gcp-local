# An ordinary GCP config for Artifact Registry: Docker repositories (one
# with immutable tags), an npm repository, a remote repository for Docker
# Hub, and read access for a service account. Nothing in it knows about
# local-stack.
#
# Locally, push to localhost:9012/PROJECT/REPOSITORY/IMAGE:
#
#   docker tag my-app localhost:9012/my-project/containers/my-app:1
#   docker push localhost:9012/my-project/containers/my-app:1
#
# A Cloud Run service in local-stack whose image is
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

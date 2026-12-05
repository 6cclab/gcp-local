# An ordinary GCP config for Artifact Registry's package formats: npm, Maven
# and Python repositories, a remote repository for npmjs, a virtual one that
# reads through both npm repositories, and a cleanup policy. Nothing in it
# knows about gcp-local.
#
# Locally, the tools use the registry's port under a prefix instead of
# LOCATION-FORMAT.pkg.dev (REGISTRY is localhost:9012 by default):
#
#   npm:    npm publish --registry http://REGISTRY/npm/my-project/npm-local/
#   Maven:  <url>http://REGISTRY/maven/my-project/maven-releases</url>
#   Python: pip install --index-url http://REGISTRY/python/my-project/python-packages/simple/ NAME
#           twine upload --repository-url http://REGISTRY/python/my-project/python-packages/ dist/*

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

resource "google_artifact_registry_repository" "npm_local" {
  repository_id = "npm-local"
  location      = "europe-west1"
  format        = "NPM"
  description   = "Internal npm packages"

  # Delete versions older than 30 days, but always keep the 5 newest of
  # each package. dry_run only logs what would go.
  cleanup_policy_dry_run = true
  cleanup_policies {
    id     = "delete-old"
    action = "DELETE"
    condition {
      older_than = "2592000s"
    }
  }
  cleanup_policies {
    id     = "keep-recent"
    action = "KEEP"
    most_recent_versions {
      keep_count = 5
    }
  }
}

resource "google_artifact_registry_repository" "maven_releases" {
  repository_id = "maven-releases"
  location      = "europe-west1"
  format        = "MAVEN"

  maven_config {
    version_policy = "RELEASE"
  }
}

resource "google_artifact_registry_repository" "python_packages" {
  repository_id = "python-packages"
  location      = "europe-west1"
  format        = "PYTHON"
}

resource "google_artifact_registry_repository" "npmjs" {
  repository_id = "npmjs"
  location      = "europe-west1"
  format        = "NPM"
  mode          = "REMOTE_REPOSITORY"

  remote_repository_config {
    description = "npmjs"
    npm_repository {
      public_repository = "NPMJS"
    }
  }
}

resource "google_artifact_registry_repository" "npm_all" {
  repository_id = "npm-all"
  location      = "europe-west1"
  format        = "NPM"
  mode          = "VIRTUAL_REPOSITORY"

  virtual_repository_config {
    upstream_policies {
      id         = "internal"
      repository = google_artifact_registry_repository.npm_local.id
      priority   = 20
    }
    upstream_policies {
      id         = "npmjs"
      repository = google_artifact_registry_repository.npmjs.id
      priority   = 10
    }
  }
}

output "npm_registry" {
  value = google_artifact_registry_repository.npm_local.registry_uri
}

output "maven_registry" {
  value = google_artifact_registry_repository.maven_releases.registry_uri
}

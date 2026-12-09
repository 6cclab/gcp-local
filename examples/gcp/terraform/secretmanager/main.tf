# Secrets with the settings Secret Manager acts on: a rotation schedule that
# sends SECRET_ROTATE messages to a topic, a time to live, delayed
# destruction of versions, and a regional secret. Nothing in it knows about
# gcp-local; `stackyard gcp terraform apply` provisions it into the emulator.

terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
}

provider "google" {
  project = "my-project"
  region  = "europe-west1"
}

resource "google_pubsub_topic" "secret_events" {
  name = "secret-events"
}

# A global secret that rotates every 30 days and expires in a year.
resource "google_secret_manager_secret" "rotating" {
  secret_id = "rotating-password"

  replication {
    auto {}
  }

  topics {
    name = google_pubsub_topic.secret_events.id
  }

  rotation {
    next_rotation_time = "2099-01-01T00:00:00Z"
    rotation_period    = "2592000s"
  }

  ttl                 = "31536000s"
  version_destroy_ttl = "86400s"

  labels = {
    team = "platform"
  }
}

resource "google_secret_manager_secret_version" "rotating" {
  secret      = google_secret_manager_secret.rotating.id
  secret_data = "first-value"
}

# A regional secret: it lives in one location and has no replication policy.
resource "google_secret_manager_regional_secret" "regional" {
  secret_id = "regional-token"
  location  = "europe-west1"

  topics {
    name = google_pubsub_topic.secret_events.id
  }

  rotation {
    next_rotation_time = "2099-01-01T00:00:00Z"
    rotation_period    = "7776000s"
  }

  version_destroy_ttl = "172800s"
}

resource "google_secret_manager_regional_secret_version" "regional" {
  secret      = google_secret_manager_regional_secret.regional.name
  secret_data = "regional-value"
}

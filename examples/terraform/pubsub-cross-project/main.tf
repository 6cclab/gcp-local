# Pub/Sub across projects: shop-dev publishes, shop-prod subscribes. An
# ordinary GCP config, with the IAM grants such a setup needs in Google
# Cloud; nothing in it knows about gcp-local.

terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
  }
}

variable "publisher_project" {
  type    = string
  default = "shop-dev"
}

variable "subscriber_project" {
  type    = string
  default = "shop-prod"
}

provider "google" {
  region = "europe-west1"
}

data "google_project" "subscriber" {
  project_id = var.subscriber_project
}

resource "google_pubsub_topic" "orders" {
  project = var.publisher_project
  name    = "orders"
}

resource "google_pubsub_topic" "orders_dead" {
  project = var.publisher_project
  name    = "orders-dead"
}

resource "google_service_account" "worker" {
  project      = var.subscriber_project
  account_id   = "orders-worker"
  display_name = "Handles orders from the publisher project"
}

# The subscriber project's subscription, on the publisher project's topic.
resource "google_pubsub_subscription" "orders" {
  project = var.subscriber_project
  name    = "orders-from-dev"
  topic   = google_pubsub_topic.orders.id

  ack_deadline_seconds = 20
  dead_letter_policy {
    dead_letter_topic     = google_pubsub_topic.orders_dead.id
    max_delivery_attempts = 5
  }
}

# The worker may attach to and read the publisher's topic...
resource "google_pubsub_topic_iam_member" "worker_subscribes" {
  project = var.publisher_project
  topic   = google_pubsub_topic.orders.name
  role    = "roles/pubsub.subscriber"
  member  = "serviceAccount:${google_service_account.worker.email}"
}

# ...and pull from its own subscription.
resource "google_pubsub_subscription_iam_member" "worker_pulls" {
  project      = var.subscriber_project
  subscription = google_pubsub_subscription.orders.name
  role         = "roles/pubsub.subscriber"
  member       = "serviceAccount:${google_service_account.worker.email}"
}

# Dead letters are published by the subscriber project's Pub/Sub service agent.
resource "google_pubsub_topic_iam_member" "dead_letters" {
  project = var.publisher_project
  topic   = google_pubsub_topic.orders_dead.name
  role    = "roles/pubsub.publisher"
  member  = "serviceAccount:service-${data.google_project.subscriber.number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

output "subscription" {
  value = google_pubsub_subscription.orders.id
}

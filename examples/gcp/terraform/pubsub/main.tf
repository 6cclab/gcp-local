# An ordinary GCP Pub/Sub config: nothing in it knows about gcp-local.
# `stackyard gcp terraform apply` provisions it into the emulator.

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

resource "google_pubsub_topic" "orders" {
  name                       = "orders"
  message_retention_duration = "86400s"
  kms_key_name               = google_kms_crypto_key.orders.id

  message_storage_policy {
    allowed_persistence_regions = ["europe-west1"]
    enforce_in_transit          = true
  }

  labels = {
    team = "shop"
  }
}

resource "google_pubsub_topic" "orders_dead_letter" {
  name = "orders-dead-letter"
}

# A pull subscription with a filter, retries and a dead-letter topic.
resource "google_pubsub_subscription" "fulfilment" {
  name                       = "orders-fulfilment"
  topic                      = google_pubsub_topic.orders.id
  ack_deadline_seconds       = 30
  message_retention_duration = "3600s"
  enable_message_ordering    = true
  filter                     = "attributes.region = \"eu\""

  retry_policy {
    minimum_backoff = "10s"
    maximum_backoff = "300s"
  }

  dead_letter_policy {
    dead_letter_topic     = google_pubsub_topic.orders_dead_letter.id
    max_delivery_attempts = 10
  }

  expiration_policy {
    ttl = ""
  }

  labels = {
    team = "warehouse"
  }
}

# A push subscription: gcp-local POSTs each message to the endpoint.
resource "google_pubsub_subscription" "webhook" {
  name  = "orders-webhook"
  topic = google_pubsub_topic.orders.id

  expiration_policy {
    ttl = "864000s"
  }

  push_config {
    push_endpoint = "http://localhost:8080/pubsub"

    oidc_token {
      service_account_email = google_service_account.webhook.email
    }
    attributes = {
      x-goog-version = "v1"
    }
  }
}

resource "google_pubsub_subscription" "dead_letter_audit" {
  name  = "orders-dead-letter-audit"
  topic = google_pubsub_topic.orders_dead_letter.id
}

output "orders_topic" {
  value = google_pubsub_topic.orders.id
}

resource "google_service_account" "webhook" {
  account_id = "orders-webhook"
}

resource "google_kms_key_ring" "orders" {
  name     = "orders"
  location = "europe-west1"
}

resource "google_kms_crypto_key" "orders" {
  name     = "orders"
  key_ring = google_kms_key_ring.orders.id
}

variable "bigtable_table" {
  type        = string
  description = "Existing Bigtable table with data and pubsub_metadata column families."
  default     = "projects/my-project/instances/orders-bt/tables/events"
}

resource "google_pubsub_subscription" "bigtable" {
  name  = "orders-bigtable"
  topic = google_pubsub_topic.orders.id

  bigtable_config {
    table          = var.bigtable_table
    write_metadata = true
  }
}

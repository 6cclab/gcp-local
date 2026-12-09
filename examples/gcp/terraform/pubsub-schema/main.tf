# An ordinary GCP Pub/Sub config with schemas and exactly-once delivery:
# nothing in it knows about gcp-local. `stackyard gcp terraform apply`
# provisions it into the emulator.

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

# Orders are Avro, sent as JSON.
resource "google_pubsub_schema" "order" {
  name = "order"
  type = "AVRO"
  definition = jsonencode({
    type = "record"
    name = "Order"
    fields = [
      { name = "id", type = "string" },
      { name = "total", type = "int" },
    ]
  })
}

# Shipments are Protocol Buffers, sent as binary.
resource "google_pubsub_schema" "shipment" {
  name       = "shipment"
  type       = "PROTOCOL_BUFFER"
  definition = <<-PROTO
    syntax = "proto3";
    message Shipment {
      string order_id = 1;
      int32 parcels = 2;
    }
  PROTO
}

# Publishing a message that doesn't match the schema fails with INVALID_ARGUMENT.
resource "google_pubsub_topic" "orders" {
  name                       = "orders"
  message_retention_duration = "86400s"

  schema_settings {
    schema   = google_pubsub_schema.order.id
    encoding = "JSON"
  }
}

resource "google_pubsub_topic" "shipments" {
  name = "shipments"

  schema_settings {
    schema   = google_pubsub_schema.shipment.id
    encoding = "BINARY"
  }
}

# Each ack ID works once, until its deadline, and the client library learns
# whether an ack went through. Acked messages are kept so you can seek back.
resource "google_pubsub_subscription" "billing" {
  name                         = "orders-billing"
  topic                        = google_pubsub_topic.orders.id
  ack_deadline_seconds         = 30
  enable_exactly_once_delivery = true
  retain_acked_messages        = true
  message_retention_duration   = "86400s"

  expiration_policy {
    ttl = ""
  }
}

output "orders_topic" {
  value = google_pubsub_topic.orders.id
}

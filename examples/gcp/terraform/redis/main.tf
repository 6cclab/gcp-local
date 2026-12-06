# An ordinary GCP config for Memorystore for Redis: a session cache that asks
# for an AUTH string, and a highly available queue store with read replicas.
# Nothing in it knows about gcp-local, which starts a real Redis server in
# Docker for each instance, at the host and port the instance reports.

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

resource "google_compute_network" "redis" {
  name = "redis-net"
}

resource "google_kms_key_ring" "redis" {
  name     = "redis-ring"
  location = "europe-west1"
}

resource "google_kms_crypto_key" "redis" {
  name     = "queue-key"
  key_ring = google_kms_key_ring.redis.id
}

data "google_project" "current" {
  project_id = var.project
}

resource "google_kms_crypto_key_iam_member" "redis" {
  crypto_key_id = google_kms_crypto_key.redis.id
  role          = "roles/cloudkms.cryptoKeyEncrypterDecrypter"
  member        = "serviceAccount:service-${data.google_project.current.number}@cloud-redis.iam.gserviceaccount.com"
}

resource "google_redis_instance" "sessions" {
  name               = "sessions"
  display_name       = "Web sessions"
  tier               = "BASIC"
  memory_size_gb     = 1
  redis_version      = "REDIS_7_0"
  auth_enabled       = true
  authorized_network = google_compute_network.redis.id

  redis_configs = {
    maxmemory-policy       = "allkeys-lru"
    notify-keyspace-events = "KEA"
  }

  labels = {
    team = "web"
  }
}

resource "google_redis_instance" "queue" {
  name                    = "queue"
  tier                    = "STANDARD_HA"
  memory_size_gb          = 2
  redis_version           = "REDIS_7_2"
  location_id             = "europe-west1-b"
  alternative_location_id = "europe-west1-c"
  read_replicas_mode      = "READ_REPLICAS_ENABLED"
  replica_count           = 2
  authorized_network      = google_compute_network.redis.id
  transit_encryption_mode = "SERVER_AUTHENTICATION"
  customer_managed_key    = google_kms_crypto_key.redis.id

  depends_on = [google_kms_crypto_key_iam_member.redis]

  maintenance_policy {
    weekly_maintenance_window {
      day = "MONDAY"
      start_time {
        hours = 3
      }
    }
  }

  persistence_config {
    persistence_mode    = "RDB"
    rdb_snapshot_period = "TWELVE_HOURS"
  }
}

output "sessions_host" {
  value = google_redis_instance.sessions.host
}

output "sessions_port" {
  value = google_redis_instance.sessions.port
}

output "sessions_auth_string" {
  value     = google_redis_instance.sessions.auth_string
  sensitive = true
}

output "queue_host" {
  value = google_redis_instance.queue.host
}

output "queue_port" {
  value = google_redis_instance.queue.port
}

output "queue_read_endpoint" {
  value = "${google_redis_instance.queue.read_endpoint}:${google_redis_instance.queue.read_endpoint_port}"
}

output "queue_ca_base64" {
  value = base64encode(google_redis_instance.queue.server_ca_certs[0].cert)
}

# A plain Cloud Storage setup, written for real GCP. local-stack reaches it
# through local_stack_override.tf (written by `local-stack terraform`), so this
# file has nothing local-stack specific in it.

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

resource "google_storage_bucket" "assets" {
  name          = "${var.project}-assets"
  location      = "EU"
  storage_class = "STANDARD"
  force_destroy = true

  versioning {
    enabled = true
  }

  labels = {
    team = "web"
  }

  lifecycle_rule {
    condition {
      age        = 30
      with_state = "ARCHIVED"
    }
    action {
      type = "Delete"
    }
  }

  cors {
    origin          = ["https://example.com"]
    method          = ["GET", "HEAD"]
    response_header = ["Content-Type"]
    max_age_seconds = 3600
  }

  website {
    main_page_suffix = "index.html"
    not_found_page   = "404.html"
  }

  logging {
    log_bucket = "${var.project}-logs"
  }

  soft_delete_policy {
    retention_duration_seconds = 0
  }
}

resource "google_storage_bucket" "logs" {
  name                        = "${var.project}-logs"
  location                    = "EUROPE-WEST1"
  force_destroy               = true
  uniform_bucket_level_access = true
}

resource "google_storage_bucket_object" "config" {
  bucket        = google_storage_bucket.assets.name
  name          = "config/app.json"
  content       = jsonencode({ feature_flags = { beta = true } })
  content_type  = "application/json"
  cache_control = "no-cache"

  metadata = {
    owner = "platform"
  }
}

resource "google_storage_bucket_object" "readme" {
  bucket = google_storage_bucket.assets.name
  name   = "README.txt"
  source = "${path.module}/README.txt"
}

resource "google_storage_bucket_acl" "assets" {
  bucket      = google_storage_bucket.assets.name
  role_entity = ["OWNER:project-owners-${data.google_project.this.number}", "READER:allUsers"]
}

resource "google_storage_default_object_acl" "assets" {
  bucket      = google_storage_bucket.assets.name
  role_entity = ["OWNER:project-owners-${data.google_project.this.number}", "READER:allUsers"]
}

resource "google_storage_object_acl" "readme" {
  bucket      = google_storage_bucket.assets.name
  object      = google_storage_bucket_object.readme.output_name
  role_entity = ["OWNER:project-owners-${data.google_project.this.number}", "READER:allAuthenticatedUsers"]
}

data "google_project" "this" {}

output "assets_url" {
  value = google_storage_bucket.assets.url
}

# Pub/Sub notifications: every new object in the assets bucket is announced
# on a topic. Cloud Storage's service agent needs to be allowed to publish.
resource "google_pubsub_topic" "asset_uploads" {
  name = "asset-uploads"
}

data "google_storage_project_service_account" "gcs" {}

resource "google_pubsub_topic_iam_member" "gcs_publishes" {
  topic  = google_pubsub_topic.asset_uploads.id
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:${data.google_storage_project_service_account.gcs.email_address}"
}

resource "google_storage_notification" "asset_uploads" {
  bucket             = google_storage_bucket.assets.name
  topic              = google_pubsub_topic.asset_uploads.id
  payload_format     = "JSON_API_V1"
  event_types        = ["OBJECT_FINALIZE"]
  object_name_prefix = "uploads/"
  custom_attributes = {
    app = "assets"
  }

  depends_on = [google_pubsub_topic_iam_member.gcs_publishes]
}

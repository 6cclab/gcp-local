# An ordinary GCP config for Cloud Run functions: nothing in it knows
# about gcp-local. `stackyard gcp terraform apply` builds and deploys them
# into the emulator (with Docker).

terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
    archive = {
      source = "hashicorp/archive"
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

# The functions' source, zipped and uploaded to a bucket.
data "archive_file" "source" {
  type        = "zip"
  source_dir  = "${path.module}/function"
  output_path = "${path.module}/build/function.zip"
}

resource "google_storage_bucket" "source" {
  name                        = "${var.project}-functions-source"
  location                    = "EU"
  uniform_bucket_level_access = true
}

resource "google_storage_bucket_object" "source" {
  name   = "function-${data.archive_file.source.output_md5}.zip"
  bucket = google_storage_bucket.source.name
  source = data.archive_file.source.output_path
}

# An HTTP function anyone can call.
resource "google_cloudfunctions2_function" "hello" {
  name        = "hello"
  location    = "europe-west1"
  description = "Says hello"

  build_config {
    runtime     = "nodejs22"
    entry_point = "hello"
    source {
      storage_source {
        bucket = google_storage_bucket.source.name
        object = google_storage_bucket_object.source.name
      }
    }
  }

  service_config {
    available_memory   = "512M"
    available_cpu      = "1"
    max_instance_count = 2
    timeout_seconds    = 30
    environment_variables = {
      GREETING = "Hello"
    }
  }
}

resource "google_cloud_run_v2_service_iam_member" "public" {
  project  = var.project
  location = google_cloudfunctions2_function.hello.location
  name     = google_cloudfunctions2_function.hello.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}

# A function that records each message published to the orders topic.
resource "google_pubsub_topic" "orders" {
  name = "orders"
}

resource "google_storage_bucket" "orders" {
  name          = "${var.project}-orders"
  location      = "EU"
  force_destroy = true
}

resource "google_cloudfunctions2_function" "record_order" {
  name     = "record-order"
  location = "europe-west1"

  build_config {
    runtime     = "nodejs22"
    entry_point = "recordOrder"
    source {
      storage_source {
        bucket = google_storage_bucket.source.name
        object = google_storage_bucket_object.source.name
      }
    }
  }

  service_config {
    environment_variables = {
      ORDERS_BUCKET = google_storage_bucket.orders.name
    }
  }

  event_trigger {
    trigger_region = "europe-west1"
    event_type     = "google.cloud.pubsub.topic.v1.messagePublished"
    pubsub_topic   = google_pubsub_topic.orders.id
    retry_policy   = "RETRY_POLICY_RETRY"
  }
}

# A function that runs for each new object in the orders bucket (so for each
# order record-order saves) and writes an audit entry to another bucket.
resource "google_storage_bucket" "audit" {
  name          = "${var.project}-audit"
  location      = "EU"
  force_destroy = true
}

# Storage triggers deliver through Pub/Sub, so Cloud Storage's service agent
# needs to be allowed to publish.
data "google_storage_project_service_account" "gcs" {}

resource "google_project_iam_member" "gcs_publishes" {
  project = var.project
  role    = "roles/pubsub.publisher"
  member  = "serviceAccount:${data.google_storage_project_service_account.gcs.email_address}"
}

resource "google_cloudfunctions2_function" "audit_order" {
  name     = "audit-order"
  location = "europe-west1"

  build_config {
    runtime     = "nodejs22"
    entry_point = "auditOrder"
    source {
      storage_source {
        bucket = google_storage_bucket.source.name
        object = google_storage_bucket_object.source.name
      }
    }
  }

  service_config {
    environment_variables = {
      AUDIT_BUCKET = google_storage_bucket.audit.name
    }
  }

  event_trigger {
    trigger_region = "europe-west1"
    event_type     = "google.cloud.storage.object.v1.finalized"
    retry_policy   = "RETRY_POLICY_RETRY"
    event_filters {
      attribute = "bucket"
      value     = google_storage_bucket.orders.name
    }
  }

  depends_on = [google_project_iam_member.gcs_publishes]
}

output "hello_url" {
  value = google_cloudfunctions2_function.hello.url
}

resource "google_firestore_database" "default" {
  name            = "(default)"
  location_id     = "eur3"
  type            = "FIRESTORE_NATIVE"
  deletion_policy = "DELETE"
}

resource "google_cloudfunctions2_function" "on_document" {
  name     = "on-document"
  location = "europe-west1"

  build_config {
    runtime     = "nodejs22"
    entry_point = "onDocument"
    source {
      storage_source {
        bucket = google_storage_bucket.source.name
        object = google_storage_bucket_object.source.name
      }
    }
  }

  service_config {
    ingress_settings   = "ALLOW_INTERNAL_ONLY"
    max_instance_count = 2
  }

  event_trigger {
    event_type = "google.cloud.firestore.document.v1.written"
    event_filters {
      attribute = "database"
      value     = google_firestore_database.default.name
    }
    event_filters {
      attribute = "document"
      value     = "orders/{orderId}"
      operator  = "match-path-pattern"
    }
  }
}

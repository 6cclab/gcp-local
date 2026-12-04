# Cloud Storage with its data-protection features, written for real GCP:
# a bucket that keeps every object for an hour, puts new objects under an
# event-based hold, keeps deleted objects for a week (soft delete) and
# encrypts with your own Cloud KMS key; and a bucket with per-object retention.
# Nothing in it knows about local-stack.
#
# As in Google Cloud, a held or retained object can't be deleted, so destroy
# only works once the holds are released and the retention policy is removed.
# And Cloud KMS keys and key rings can't be deleted: apply again on the same
# stack fails because the key ring exists. Import it, or run
# `local-stack reset` to start over.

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
  region  = "us-central1"
}

resource "google_kms_key_ring" "vault" {
  name     = "vault"
  location = "us"
}

resource "google_kms_crypto_key" "vault" {
  name     = "vault"
  key_ring = google_kms_key_ring.vault.id
}

# Cloud Storage encrypts with the key through its project service agent, which
# has to be allowed to use it.
data "google_storage_project_service_account" "gcs" {}

resource "google_kms_crypto_key_iam_member" "gcs_uses_key" {
  crypto_key_id = google_kms_crypto_key.vault.id
  role          = "roles/cloudkms.cryptoKeyEncrypterDecrypter"
  member        = "serviceAccount:${data.google_storage_project_service_account.gcs.email_address}"
}

resource "google_storage_bucket" "vault" {
  name          = "${var.project}-vault"
  location      = "US"
  force_destroy = true

  # Objects can't be deleted or replaced for an hour after the hold on them
  # is released.
  retention_policy {
    retention_period = 3600
  }
  default_event_based_hold = true

  # A deleted object can be restored for a week.
  soft_delete_policy {
    retention_duration_seconds = 604800
  }

  encryption {
    default_kms_key_name = google_kms_crypto_key.vault.id
  }

  depends_on = [google_kms_crypto_key_iam_member.gcs_uses_key]
}

resource "google_storage_bucket_object" "record" {
  bucket  = google_storage_bucket.vault.name
  name    = "records/2026.txt"
  content = "kept"

  # The bucket's default, spelled out so the plan matches what Google returns.
  event_based_hold = true
}

# Retention on single objects, instead of a policy on the bucket.
resource "google_storage_bucket" "ledger" {
  name                    = "${var.project}-ledger"
  location                = "US"
  force_destroy           = true
  enable_object_retention = true

  soft_delete_policy {
    retention_duration_seconds = 0
  }
}

resource "google_storage_bucket_object" "entry" {
  bucket  = google_storage_bucket.ledger.name
  name    = "entries/1.txt"
  content = "booked"

  retention {
    mode              = "Unlocked"
    retain_until_time = "2099-01-01T00:00:00Z"
  }
}

output "vault_key" {
  value = google_kms_crypto_key.vault.id
}

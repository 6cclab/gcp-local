# An ordinary GCP config for Cloud KMS: a key ring with a rotating
# encryption key, a signing key, an IAM binding, and a value encrypted with
# the key at apply time. Nothing in it knows about local-stack.
#
# As in Google Cloud, key rings and keys can't be deleted: destroy removes
# them from the state and schedules every key version for destruction, and
# applying again fails because the key ring exists. Import it, or run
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
  region  = "europe-west1"
}

resource "google_kms_key_ring" "app" {
  name     = "app"
  location = "europe-west1"
}

resource "google_kms_crypto_key" "data" {
  name            = "data"
  key_ring        = google_kms_key_ring.app.id
  rotation_period = "7776000s" # 90 days

  labels = {
    team = "payments"
  }
}

resource "google_kms_crypto_key" "release_signing" {
  name     = "release-signing"
  key_ring = google_kms_key_ring.app.id
  purpose  = "ASYMMETRIC_SIGN"

  version_template {
    algorithm = "EC_SIGN_P256_SHA256"
  }
}

resource "google_service_account" "app" {
  account_id   = "orders-app"
  display_name = "Orders app"
}

resource "google_kms_crypto_key_iam_member" "app_uses_data_key" {
  crypto_key_id = google_kms_crypto_key.data.id
  role          = "roles/cloudkms.cryptoKeyEncrypterDecrypter"
  member        = "serviceAccount:${google_service_account.app.email}"
}

# Encrypted at apply time with the data key; only the ciphertext is stored.
resource "google_kms_secret_ciphertext" "db_password" {
  crypto_key = google_kms_crypto_key.data.id
  plaintext  = "correct horse battery staple"
}

data "google_kms_crypto_key_version" "release_signing" {
  crypto_key = google_kms_crypto_key.release_signing.id
}

output "db_password_ciphertext" {
  value = google_kms_secret_ciphertext.db_password.ciphertext
}

output "release_public_key" {
  value = data.google_kms_crypto_key_version.release_signing.public_key[0].pem
}

# An ordinary GCP config for Cloud KMS: a key ring with a rotating
# encryption key, a signing key, an IAM binding, and a value encrypted with
# the key at apply time. Nothing in it knows about gcp-local.
#
# As in Google Cloud, key rings and keys can't be deleted: destroy removes
# them from the state and schedules every key version for destruction, and
# applying again fails because the key ring exists. Import it, or run
# `stackyard gcp reset` to start over.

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

# A raw AES key: RawEncrypt and RawDecrypt give the bare AES-GCM output.
resource "google_kms_crypto_key" "raw" {
  name     = "raw-gcm"
  key_ring = google_kms_key_ring.app.id
  purpose  = "RAW_ENCRYPT_DECRYPT"

  version_template {
    algorithm = "AES_256_GCM"
  }
}

# Key material you made yourself goes in through an import job: wrap it with
# the job's public key, then import it as a version of an import-only key.
resource "google_kms_key_ring_import_job" "migration" {
  key_ring         = google_kms_key_ring.app.id
  import_job_id    = "migration"
  import_method    = "RSA_OAEP_3072_SHA256_AES_256"
  protection_level = "SOFTWARE"
}

resource "google_kms_crypto_key" "imported" {
  name                          = "imported"
  key_ring                      = google_kms_key_ring.app.id
  import_only                   = true
  skip_initial_version_creation = true
}

# Autokey: a project in a folder asks for a key by resource type, and the
# folder's config names the project that holds the keys. The organization
# comes from gcp-local's config.
resource "google_folder" "autokey" {
  display_name        = "Autokey"
  parent              = "organizations/123456789012"
  deletion_protection = false
}

resource "google_project" "autokey_app" {
  project_id      = "autokey-app"
  name            = "Autokey app"
  folder_id       = google_folder.autokey.folder_id
  deletion_policy = "DELETE"
}

resource "google_kms_autokey_config" "folder" {
  folder      = google_folder.autokey.folder_id
  key_project = "projects/${var.project}"
}

resource "google_kms_key_handle" "bucket" {
  name                   = "bucket-key"
  project                = google_project.autokey_app.project_id
  location               = "europe-west1"
  resource_type_selector = "storage.googleapis.com/Bucket"

  depends_on = [google_kms_autokey_config.folder]
}

# Encrypted at apply time with the data key; only the ciphertext is stored.
resource "google_kms_secret_ciphertext" "db_password" {
  crypto_key = google_kms_crypto_key.data.id
  plaintext  = "correct horse battery staple"
}

data "google_kms_crypto_key_version" "release_signing" {
  crypto_key = google_kms_crypto_key.release_signing.id
}

output "bucket_key" {
  value = google_kms_key_handle.bucket.kms_key
}

output "db_password_ciphertext" {
  value = google_kms_secret_ciphertext.db_password.ciphertext
}

output "release_public_key" {
  value = data.google_kms_crypto_key_version.release_signing.public_key[0].pem
}

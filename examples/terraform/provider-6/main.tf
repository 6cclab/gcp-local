# Resources the Google provider before 8.0 calls through its older clients,
# which sent gcp-local's endpoints the API version twice, and crashed on a DNS
# record set. Pinned to 6.x on purpose; the other examples get the newest.
terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.0"
    }
  }
}

provider "google" {
  project = "my-project"
  region  = "europe-west1"
}

data "google_project" "this" {}

resource "google_project_service" "run" {
  service = "run.googleapis.com"
}

resource "google_project_iam_member" "auditor" {
  project = data.google_project.this.project_id
  role    = "roles/viewer"
  member  = "user:auditor@example.com"
}

resource "google_service_account" "legacy" {
  account_id = "legacy-worker"
}

resource "google_service_account_iam_member" "auditor_acts_as" {
  service_account_id = google_service_account.legacy.name
  role               = "roles/iam.serviceAccountUser"
  member             = "user:auditor@example.com"
}

resource "google_kms_key_ring" "legacy" {
  name     = "legacy"
  location = "europe-west1"
}

resource "google_kms_crypto_key" "legacy" {
  name     = "legacy"
  key_ring = google_kms_key_ring.legacy.id
}

resource "google_kms_crypto_key_iam_member" "worker_uses" {
  crypto_key_id = google_kms_crypto_key.legacy.id
  role          = "roles/cloudkms.cryptoKeyEncrypterDecrypter"
  member        = google_service_account.legacy.member
}

resource "google_dns_managed_zone" "legacy" {
  name     = "legacy-internal"
  dns_name = "legacy.internal."
}

resource "google_dns_record_set" "worker" {
  managed_zone = google_dns_managed_zone.legacy.name
  name         = "worker.legacy.internal."
  type         = "A"
  ttl          = 300
  rrdatas      = ["10.0.0.7"]
}

output "project_number" {
  value = data.google_project.this.number
}

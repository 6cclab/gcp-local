terraform {
  required_providers {
    google-beta = {
      source  = "hashicorp/google-beta"
      version = "~> 7.0"
    }
  }
}

provider "google-beta" {
  project = "my-project"
}

resource "google_firebase_hosting_site" "example" {
  provider = google-beta
  site_id  = "my-project-preview"
}

resource "google_firebase_hosting_version" "example" {
  provider = google-beta
  site_id  = google_firebase_hosting_site.example.site_id

  config {
    rewrites {
      glob = "**"
      path = "/index.html"
    }
  }
}

resource "google_firebase_hosting_channel" "example" {
  provider   = google-beta
  site_id    = google_firebase_hosting_site.example.site_id
  channel_id = "preview"
}

resource "google_firebase_hosting_release" "example" {
  provider     = google-beta
  site_id      = google_firebase_hosting_site.example.site_id
  channel_id   = google_firebase_hosting_channel.example.channel_id
  version_name = google_firebase_hosting_version.example.name
  message      = "Example release"
}

resource "google_runtimeconfig_config" "example" {
  provider    = google-beta
  name        = "example"
  description = "Example first-generation function configuration"
}

resource "google_runtimeconfig_variable" "greeting" {
  provider = google-beta
  parent   = google_runtimeconfig_config.example.name
  name     = "greeting"
  text     = "hello"
}

resource "google_firebaserules_ruleset" "storage" {
  provider = google-beta
  source {
    files {
      name    = "storage.rules"
      content = "service firebase.storage { match /b/{bucket}/o { match /{all=**} { allow read: if false; } } }"
    }
  }
}

resource "google_firebaserules_release" "storage" {
  provider     = google-beta
  name         = "firebase.storage/my-project.firebasestorage.app"
  ruleset_name = google_firebaserules_ruleset.storage.name
}

output "version_name" {
  value = google_firebase_hosting_version.example.name
}

output "release_name" {
  value = google_firebase_hosting_release.example.name
}

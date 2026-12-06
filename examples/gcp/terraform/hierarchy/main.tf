terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
}

provider "google" {
  project = "my-project"
}

# gcp-local has one organization, set in its config:
#   {"organization": {"id": "123456789012", "display_name": "example.com"}}
data "google_organization" "org" {
  domain = "example.com"
}

resource "google_folder" "engineering" {
  display_name        = "Engineering"
  parent              = data.google_organization.org.name
  deletion_protection = false
}

resource "google_folder" "production" {
  display_name        = "Production"
  parent              = google_folder.engineering.name
  deletion_protection = false
}

resource "google_project" "shop" {
  name            = "Shop"
  project_id      = "shop-prod-1"
  folder_id       = google_folder.production.name
  deletion_policy = "DELETE"
}

resource "google_cloud_identity_group" "engineers" {
  display_name = "Engineers"
  parent       = "customers/${data.google_organization.org.directory_customer_id}"

  group_key {
    id = "engineers@example.com"
  }

  labels = {
    "cloudidentity.googleapis.com/groups.discussion_forum" = ""
  }
}

resource "google_cloud_identity_group_membership" "ana" {
  group = google_cloud_identity_group.engineers.id

  preferred_member_key {
    id = "ana@example.com"
  }

  roles {
    name = "MEMBER"
  }
}

# A grant on the folder reaches the projects in it, Production's included.
resource "google_folder_iam_member" "viewers" {
  folder = google_folder.engineering.name
  role   = "roles/viewer"
  member = "group:${google_cloud_identity_group.engineers.group_key[0].id}"
}

# A grant on the organization reaches every folder and project.
resource "google_organization_iam_member" "folder_viewer" {
  org_id = data.google_organization.org.org_id
  role   = "roles/resourcemanager.folderViewer"
  member = "user:auditor@example.com"
}

output "engineering_id" {
  value = google_folder.engineering.name
}

output "group_id" {
  value = google_cloud_identity_group.engineers.id
}

output "membership_id" {
  value = google_cloud_identity_group_membership.ana.id
}

output "folder_member_id" {
  value = "${google_folder.engineering.name} roles/viewer group:engineers@example.com"
}

output "production_id" {
  value = google_folder.production.folder_id
}

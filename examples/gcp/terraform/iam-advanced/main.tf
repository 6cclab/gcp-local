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

data "google_project" "current" {
  project_id = "my-project"
}

resource "google_project_iam_custom_role" "secret_reader" {
  project     = data.google_project.current.project_id
  role_id     = "prodSecretReader"
  title       = "Production secret reader"
  stage       = "GA"
  permissions = ["secretmanager.versions.access"]
}

resource "google_project_iam_binding" "production" {
  project = data.google_project.current.project_id
  role    = google_project_iam_custom_role.secret_reader.name
  members = ["user:reader@example.com", "user:operator@example.com"]

  condition {
    title       = "production_secrets"
    description = "Limit access to production secrets"
    expression  = "resource.name.startsWith('projects/${data.google_project.current.number}/secrets/prod-')"
  }
}

resource "google_iam_deny_policy" "production" {
  parent       = urlencode("cloudresourcemanager.googleapis.com/projects/${data.google_project.current.project_id}")
  name         = "production-access"
  display_name = "Block production secret access except for the operator"

  rules {
    deny_rule {
      denied_principals    = ["principalSet://goog/public:all"]
      exception_principals = ["principal://goog/subject/operator@example.com"]
      denied_permissions   = ["secretmanager.googleapis.com/versions.access"]
    }
  }
}

output "deny_import_id" {
  value = "${google_iam_deny_policy.production.parent}/${google_iam_deny_policy.production.name}"
}

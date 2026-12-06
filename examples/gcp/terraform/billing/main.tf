terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.0"
    }
  }
}

provider "google" {
  project = "my-project"
}

variable "link_project" {
  type    = bool
  default = true
}

data "google_billing_account" "local" {
  display_name = "gcp-local billing account"
  open         = true
}

resource "google_project" "billed" {
  project_id      = "billing-example"
  name            = "Billing example"
  billing_account = var.link_project ? trimprefix(data.google_billing_account.local.id, "billingAccounts/") : null
  deletion_policy = "DELETE"
}

resource "google_billing_subaccount" "team" {
  display_name           = "Team billing"
  master_billing_account = data.google_billing_account.local.name
}

resource "google_billing_account_iam_member" "viewer" {
  billing_account_id = google_billing_subaccount.team.billing_account_id
  role               = "roles/billing.viewer"
  member             = "user:finance@example.com"
}

resource "google_billing_project_info" "linked" {
  project         = "billing-linked"
  billing_account = google_billing_subaccount.team.billing_account_id
}

resource "google_pubsub_topic" "budget" {
  name = "budget-notifications"
}

resource "google_pubsub_topic_iam_member" "budget_publisher" {
  topic  = google_pubsub_topic.budget.name
  role   = "roles/pubsub.publisher"
  member = "serviceAccount:billing-budget-alert@system.gserviceaccount.com"
}

resource "google_billing_budget" "monthly" {
  billing_account = data.google_billing_account.local.id
  display_name    = "Team monthly budget"

  amount {
    specified_amount {
      currency_code = "USD"
      units         = "100"
    }
  }

  threshold_rules {
    threshold_percent = 0.5
    spend_basis       = "CURRENT_SPEND"
  }

  threshold_rules {
    threshold_percent = 0.9
    spend_basis       = "CURRENT_SPEND"
  }

  all_updates_rule {
    pubsub_topic   = google_pubsub_topic.budget.id
    schema_version = "1.0"
  }
}

output "budget_id" {
  value = google_billing_budget.monthly.id
}

# An ordinary GCP config for Cloud Workflows: a workflow that archives an
# order with an HTTP call and announces it on a Pub/Sub topic. Nothing in it
# knows about gcp-local, which runs each execution in the background.
#
# Run it with the Executions API (gcloud workflows run process-order
# --data='{"id": 7}', or the client libraries) and read the result.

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

# Where the workflow posts each order. Locally, this is gcp-local's Cloud
# Storage upload URL, so each run leaves an object behind; in Google Cloud it
# would be your archive service's URL.
variable "archive_url" {
  type    = string
  default = "http://localhost:9001/upload/storage/v1/b/my-project-order-archive/o?uploadType=media&name=latest.json"
}

provider "google" {
  project = var.project
  region  = "europe-west1"
}

resource "google_service_account" "workflows" {
  account_id   = "order-workflows"
  display_name = "Runs the order workflows"
}

resource "google_storage_bucket" "archive" {
  name          = "${var.project}-order-archive"
  location      = "EU"
  force_destroy = true
}

resource "google_pubsub_topic" "orders" {
  name = "orders"
}

resource "google_pubsub_subscription" "order_audit" {
  name  = "order-audit"
  topic = google_pubsub_topic.orders.id
}

resource "google_workflows_workflow" "process_order" {
  name                    = "process-order"
  region                  = "europe-west1"
  description             = "Archives an order and announces it"
  service_account         = google_service_account.workflows.email
  call_log_level          = "LOG_ERRORS_ONLY"
  execution_history_level = "EXECUTION_HISTORY_DETAILED"

  # The provider refuses to destroy a workflow while this is true (its default).
  deletion_protection = false

  labels = {
    team = "shop"
  }

  user_env_vars = {
    ARCHIVE_URL = var.archive_url
    TOPIC       = google_pubsub_topic.orders.name
  }

  # $${...} is the workflow's own expression syntax; Terraform turns it
  # into ${...}.
  source_contents = <<-EOT
  main:
    params: [order]
    steps:
      - archive:
          try:
            call: http.post
            args:
              url: $${sys.get_env("ARCHIVE_URL")}
              body: $${order}
            result: stored
          retry: $${http.default_retry}
      - announce:
          call: googleapis.pubsub.v1.projects.topics.publish
          args:
            topic: $${"projects/" + sys.get_env("GOOGLE_CLOUD_PROJECT_ID") + "/topics/" + sys.get_env("TOPIC")}
            body:
              messages:
                - data: $${base64.encode(json.encode_to_string(order))}
          result: published
      - done:
          return:
            id: $${order.id}
            archived: $${stored.code == 200}
            messages: $${len(published.messageIds)}
  EOT

  depends_on = [google_storage_bucket.archive, google_pubsub_subscription.order_audit]
}

# A workflow that waits for an HTTP request. Its callback URL is on the
# Executions API (GET .../executions/ID/callbacks lists it); a POST to it
# resumes the execution. Locally the URL points at gcp-local's Workflows port.
resource "google_workflows_workflow" "await_approval" {
  name                = "await-approval"
  region              = "europe-west1"
  description         = "Waits for an approval sent as an HTTP request"
  service_account     = google_service_account.workflows.email
  deletion_protection = false

  source_contents = <<-EOT
  main:
    steps:
      - make_endpoint:
          call: events.create_callback_endpoint
          args:
            http_callback_method: POST
          result: callback
      - wait:
          call: events.await_callback
          args:
            callback: $${callback}
            timeout: 3600
          result: request
      - done:
          return:
            approved: $${request.http_request.body.approved}
  EOT
}

output "approval_workflow" {
  value = google_workflows_workflow.await_approval.id
}

output "workflow" {
  value = google_workflows_workflow.process_order.id
}

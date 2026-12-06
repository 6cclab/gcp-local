# An ordinary GCP config for Eventarc: a Cloud Run service that gets orders
# published to Pub/Sub, and files finalized in a bucket, as CloudEvents.
# Nothing in it knows about gcp-local, which delivers both kinds of event
# to the service running in Docker.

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

data "google_project" "this" {}

resource "google_pubsub_topic" "orders" {
  name = "orders"
}

resource "google_storage_bucket" "uploads" {
  name          = "${var.project}-uploads"
  location      = "EUROPE-WEST1"
  force_destroy = true
}

# Cloud Storage publishes its events to Pub/Sub as its service agent.
data "google_storage_project_service_account" "gcs" {}

resource "google_project_iam_member" "gcs_publishes" {
  project = var.project
  role    = "roles/pubsub.publisher"
  member  = "serviceAccount:${data.google_storage_project_service_account.gcs.email_address}"
}

resource "google_service_account" "events" {
  account_id   = "event-delivery"
  display_name = "Delivers events to the processor"
}

resource "google_project_iam_member" "events_receive" {
  project = var.project
  role    = "roles/eventarc.eventReceiver"
  member  = "serviceAccount:${google_service_account.events.email}"
}

resource "google_cloud_run_v2_service" "processor" {
  name                = "processor"
  location            = "europe-west1"
  deletion_protection = false

  template {
    containers {
      image = "us-docker.pkg.dev/cloudrun/container/hello"
    }
  }
}

resource "google_cloud_run_v2_service_iam_member" "events_invoke" {
  name     = google_cloud_run_v2_service.processor.name
  location = google_cloud_run_v2_service.processor.location
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.events.email}"
}

resource "google_eventarc_trigger" "orders" {
  name            = "orders"
  location        = "europe-west1"
  service_account = google_service_account.events.email

  matching_criteria {
    attribute = "type"
    value     = "google.cloud.pubsub.topic.v1.messagePublished"
  }

  transport {
    pubsub {
      topic = google_pubsub_topic.orders.id
    }
  }

  destination {
    cloud_run_service {
      service = google_cloud_run_v2_service.processor.name
      region  = "europe-west1"
      path    = "/orders"
    }
  }

  labels = {
    team = "fulfilment"
  }

  depends_on = [google_project_iam_member.events_receive]
}

resource "google_eventarc_trigger" "uploads" {
  name            = "uploads"
  location        = "europe-west1"
  service_account = google_service_account.events.email

  matching_criteria {
    attribute = "type"
    value     = "google.cloud.storage.object.v1.finalized"
  }

  matching_criteria {
    attribute = "bucket"
    value     = google_storage_bucket.uploads.name
  }

  destination {
    cloud_run_service {
      service = google_cloud_run_v2_service.processor.name
      region  = "europe-west1"
      path    = "/uploads"
    }
  }

  depends_on = [google_project_iam_member.gcs_publishes, google_project_iam_member.events_receive]
}

output "orders_subscription" {
  value = google_eventarc_trigger.orders.transport[0].pubsub[0].subscription
}

resource "google_workflows_workflow" "audit" {
  name                = "audit-events"
  region              = "europe-west1"
  service_account     = google_service_account.events.email
  deletion_protection = false

  source_contents = <<-EOT
    main:
      params: [event]
      steps:
        - done:
            return: $${event}
  EOT
}

resource "google_project_iam_member" "events_run_workflow" {
  project = var.project
  role    = "roles/workflows.invoker"
  member  = "serviceAccount:${google_service_account.events.email}"
}

resource "google_eventarc_trigger" "secret_created" {
  name            = "secret-created"
  location        = "europe-west1"
  service_account = google_service_account.events.email

  matching_criteria {
    attribute = "type"
    value     = "google.cloud.audit.log.v1.written"
  }

  matching_criteria {
    attribute = "serviceName"
    value     = "secretmanager.googleapis.com"
  }

  matching_criteria {
    attribute = "methodName"
    value     = "google.cloud.secretmanager.v1.SecretManagerService.CreateSecret"
  }

  matching_criteria {
    attribute = "resourceName"
    value     = "projects/${data.google_project.this.number}/secrets/*"
    operator  = "match-path-pattern"
  }

  destination {
    workflow = google_workflows_workflow.audit.id
  }

  depends_on = [google_project_iam_member.events_receive, google_project_iam_member.events_run_workflow]
}

resource "google_eventarc_channel" "partner" {
  name                 = "partner-events"
  location             = "europe-west1"
  third_party_provider = "projects/${var.project}/locations/europe-west1/providers/datadog"
}

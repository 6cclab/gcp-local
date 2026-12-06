terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
    kubernetes = {
      source = "hashicorp/kubernetes"
    }
  }
}

variable "project" {
  type    = string
  default = "my-project"
}

provider "google" {
  project = var.project
}

data "google_client_config" "current" {}

resource "google_container_cluster" "local" {
  name                     = "local-cluster"
  location                 = "europe-west1-b"
  remove_default_node_pool = true
  initial_node_count       = 1
  deletion_protection      = false

  workload_identity_config {
    workload_pool = "${var.project}.svc.id.goog"
  }
}

resource "google_container_node_pool" "workers" {
  name               = "workers"
  location           = google_container_cluster.local.location
  cluster            = google_container_cluster.local.name
  initial_node_count = 2

  autoscaling {
    min_node_count = 1
    max_node_count = 3
  }

  node_config {
    machine_type = "e2-medium"
    workload_metadata_config {
      mode = "GKE_METADATA"
    }
    labels = {
      workload = "demo"
    }
    taint {
      key    = "workload"
      value  = "demo"
      effect = "NO_SCHEDULE"
    }
  }
}

provider "kubernetes" {
  host                   = "https://${google_container_cluster.local.endpoint}"
  cluster_ca_certificate = base64decode(google_container_cluster.local.master_auth[0].cluster_ca_certificate)
  token                  = data.google_client_config.current.access_token
}

resource "kubernetes_namespace_v1" "demo" {
  metadata {
    name = "gke-demo"
  }
}

resource "kubernetes_config_map_v1" "demo" {
  metadata {
    name      = "example"
    namespace = kubernetes_namespace_v1.demo.metadata[0].name
  }
  data = {
    message = "Hello from gcp-local"
  }
}


resource "google_service_account" "demo" {
  account_id = "gke-demo"
}

resource "kubernetes_service_account_v1" "demo" {
  metadata {
    name      = "demo"
    namespace = kubernetes_namespace_v1.demo.metadata[0].name
    annotations = {
      "iam.gke.io/gcp-service-account" = google_service_account.demo.email
    }
  }
}

resource "google_service_account_iam_member" "workload_identity" {
  service_account_id = google_service_account.demo.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${var.project}.svc.id.goog[${kubernetes_namespace_v1.demo.metadata[0].name}/${kubernetes_service_account_v1.demo.metadata[0].name}]"
}

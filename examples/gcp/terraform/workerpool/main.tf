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

resource "google_cloud_run_v2_worker_pool" "workers" {
  name                = "background-workers"
  location            = "europe-west1"
  deletion_protection = false

  scaling {
    scaling_mode          = "MANUAL"
    manual_instance_count = 2
  }

  template {
    containers {
      image   = "alpine:3.20"
      command = ["sleep", "3600"]
    }
  }
}

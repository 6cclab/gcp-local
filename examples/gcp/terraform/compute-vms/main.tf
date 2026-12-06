terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
  }
}

provider "google" {
  project = "my-project"
  region  = "europe-west1"
  zone    = "europe-west1-b"
}

data "google_compute_image" "debian" {
  project = "debian-cloud"
  family  = "debian-12"
}

resource "google_compute_network" "vm" {
  name                    = "vm-network"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "vm" {
  name          = "vm-subnet"
  ip_cidr_range = "10.42.0.0/24"
  network       = google_compute_network.vm.id
}

resource "google_service_account" "vm" {
  account_id   = "vm-workload"
  display_name = "VM workload"
}

resource "google_compute_disk" "data" {
  name = "vm-data"
  type = "pd-standard"
  size = 12
}

resource "google_compute_instance" "vm" {
  name         = "local-vm"
  machine_type = "e2-small"

  boot_disk {
    initialize_params {
      image = data.google_compute_image.debian.self_link
    }
  }

  attached_disk {
    source      = google_compute_disk.data.id
    device_name = "data"
  }

  network_interface {
    subnetwork = google_compute_subnetwork.vm.id
    access_config {}
  }

  metadata = {
    startup-script = <<-SCRIPT
      #!/bin/sh
      echo "Startup complete" | tee /mnt/disks/boot/started
    SCRIPT
  }

  service_account {
    email  = google_service_account.vm.email
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
}

resource "google_compute_instance_template" "worker" {
  name         = "vm-worker"
  machine_type = "e2-small"

  disk {
    boot         = true
    auto_delete  = true
    source_image = data.google_compute_image.debian.self_link
  }

  network_interface {
    subnetwork = google_compute_subnetwork.vm.id
  }
}

resource "google_compute_instance_group_manager" "workers" {
  name               = "vm-workers"
  base_instance_name = "worker"
  target_size        = 2

  version {
    instance_template = google_compute_instance_template.worker.self_link
  }

  named_port {
    name = "http"
    port = 8080
  }
}

resource "google_compute_snapshot" "data" {
  name        = "vm-data-snapshot"
  source_disk = google_compute_disk.data.id
}

resource "google_compute_disk" "restored" {
  name     = "vm-data-restored"
  snapshot = google_compute_snapshot.data.self_link
  size     = 12
  type     = "pd-standard"
}

resource "google_compute_autoscaler" "workers" {
  name   = "vm-workers"
  target = google_compute_instance_group_manager.workers.self_link

  autoscaling_policy {
    min_replicas    = 2
    max_replicas    = 4
    cooldown_period = 60

    cpu_utilization {
      target = 0.7
    }
  }
}

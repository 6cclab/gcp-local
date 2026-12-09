# VPC networks, peerings, Shared VPC, HA VPN, firewall and PSC resources.
# stackyard gcp terraform uses the same configuration with local API endpoints.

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

variable "region" {
  type    = string
  default = "europe-west1"
}

provider "google" {
  project = var.project
  region  = var.region
}

data "google_compute_zones" "available" {
  region = var.region
}

data "google_compute_default_service_account" "default" {}

resource "google_compute_network" "main" {
  name                    = "main"
  auto_create_subnetworks = false
  routing_mode            = "GLOBAL"
}

resource "google_compute_subnetwork" "workloads" {
  name                     = "workloads"
  network                  = google_compute_network.main.id
  region                   = var.region
  ip_cidr_range            = "10.10.0.0/20"
  private_ip_google_access = true

  secondary_ip_range {
    range_name    = "pods"
    ip_cidr_range = "10.20.0.0/16"
  }
  secondary_ip_range {
    range_name    = "services"
    ip_cidr_range = "10.30.0.0/20"
  }
}

resource "google_compute_firewall" "ssh_from_iap" {
  name          = "allow-ssh-from-iap"
  network       = google_compute_network.main.name
  source_ranges = ["35.235.240.0/20"]
  target_tags   = ["ssh"]

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}

resource "google_compute_firewall" "internal" {
  name          = "allow-internal"
  network       = google_compute_network.main.name
  priority      = 900
  source_ranges = ["10.0.0.0/8"]

  allow {
    protocol = "tcp"
  }
  allow {
    protocol = "udp"
  }
  allow {
    protocol = "icmp"
  }
}

resource "google_compute_firewall" "deny_egress" {
  name               = "deny-egress-to-metadata-ranges"
  network            = google_compute_network.main.name
  direction          = "EGRESS"
  destination_ranges = ["169.254.0.0/16"]

  deny {
    protocol = "all"
  }

  log_config {
    metadata = "INCLUDE_ALL_METADATA"
  }
}

resource "google_compute_router" "main" {
  name    = "main"
  network = google_compute_network.main.id
  region  = var.region

  bgp {
    asn = 64514
  }
}

resource "google_compute_router_nat" "main" {
  name                               = "main"
  router                             = google_compute_router.main.name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"

  log_config {
    enable = true
    filter = "ERRORS_ONLY"
  }
}

resource "google_compute_address" "db_proxy" {
  name         = "db-proxy"
  region       = var.region
  address_type = "INTERNAL"
  subnetwork   = google_compute_subnetwork.workloads.id
}

resource "google_compute_global_address" "private_services" {
  name          = "private-services"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 16
  network       = google_compute_network.main.id
}

resource "google_compute_route" "to_vpn" {
  name        = "to-on-prem"
  network     = google_compute_network.main.name
  dest_range  = "192.168.0.0/16"
  next_hop_ip = "10.10.0.100"
  priority    = 500
  depends_on  = [google_compute_subnetwork.workloads]
}

# A second network, peered both ways.
resource "google_compute_network" "shared" {
  name                    = "shared"
  auto_create_subnetworks = false
}

resource "google_compute_network_peering" "main_to_shared" {
  name         = "main-to-shared"
  network      = google_compute_network.main.self_link
  peer_network = google_compute_network.shared.self_link
}

resource "google_compute_network_peering" "shared_to_main" {
  name         = "shared-to-main"
  network      = google_compute_network.shared.self_link
  peer_network = google_compute_network.main.self_link
  depends_on   = [google_compute_network_peering.main_to_shared]
}

output "zones" {
  value = data.google_compute_zones.available.names
}

output "db_proxy_ip" {
  value = google_compute_address.db_proxy.address
}

output "default_service_account" {
  value = data.google_compute_default_service_account.default.email
}

resource "google_compute_network" "auto" {
  name                    = "auto"
  auto_create_subnetworks = true
}

resource "google_compute_network_firewall_policy" "workloads" {
  name = "workload-policy"
}

resource "google_compute_network_firewall_policy_rule" "allow_https" {
  firewall_policy = google_compute_network_firewall_policy.workloads.name
  priority        = 100
  action          = "allow"
  direction       = "INGRESS"

  match {
    src_ip_ranges = ["10.10.0.0/20"]
    layer4_configs {
      ip_protocol = "tcp"
      ports       = ["443"]
    }
  }
}

resource "google_compute_network_firewall_policy_association" "workloads" {
  name              = "workload-policy"
  firewall_policy   = google_compute_network_firewall_policy.workloads.name
  attachment_target = google_compute_network.main.id
}

resource "google_compute_ha_vpn_gateway" "main" {
  name    = "main-vpn"
  region  = var.region
  network = google_compute_network.main.id
}

resource "google_project" "service" {
  name            = "Network service project"
  project_id      = "network-service-project"
  deletion_policy = "DELETE"
}

resource "google_compute_shared_vpc_host_project" "main" {
  project = var.project
}

resource "google_compute_shared_vpc_service_project" "application" {
  host_project    = google_compute_shared_vpc_host_project.main.project
  service_project = google_project.service.project_id
}

resource "google_compute_subnetwork" "psc_nat" {
  name          = "psc-nat"
  network       = google_compute_network.main.id
  region        = var.region
  ip_cidr_range = "10.32.0.0/24"
  purpose       = "PRIVATE_SERVICE_CONNECT"
}

resource "google_compute_region_health_check" "psc" {
  name = "psc-tcp"

  tcp_health_check {
    port = 443
  }
}

resource "google_compute_region_backend_service" "psc" {
  name                  = "psc-producer"
  load_balancing_scheme = "INTERNAL"
  protocol              = "TCP"
  health_checks         = [google_compute_region_health_check.psc.id]
}

resource "google_compute_forwarding_rule" "psc" {
  name                  = "psc-producer"
  load_balancing_scheme = "INTERNAL"
  backend_service       = google_compute_region_backend_service.psc.id
  subnetwork            = google_compute_subnetwork.workloads.id
  ports                 = ["443"]
}

resource "google_compute_service_attachment" "psc" {
  name                  = "psc-service"
  region                = var.region
  target_service        = google_compute_forwarding_rule.psc.id
  nat_subnets           = [google_compute_subnetwork.psc_nat.id]
  connection_preference = "ACCEPT_AUTOMATIC"
  enable_proxy_protocol = false
}

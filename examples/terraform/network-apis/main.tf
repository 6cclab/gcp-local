# The network pieces around Cloud Run that a real config has: a public
# wildcard certificate from Certificate Manager, a Serverless VPC Access
# connector, and a service connection policy for Private Service Connect.
# Nothing in it is specific to gcp-local.
terraform {
  required_providers {
    google = { source = "hashicorp/google" }
  }
}

provider "google" {
  project = "my-project"
  region  = "europe-west1"
}

resource "google_compute_network" "vpc" {
  name                    = "apps"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "psc" {
  name          = "psc"
  network       = google_compute_network.vpc.id
  ip_cidr_range = "10.30.0.0/24"
}

# Certificate Manager: prove control of the domain with a DNS record, then
# a Google-managed wildcard certificate, served through a certificate map.
resource "google_certificate_manager_dns_authorization" "shop" {
  name   = "shop"
  domain = "shop.example.com"
}

resource "google_certificate_manager_certificate" "wildcard" {
  name = "shop-wildcard"
  managed {
    domains            = ["shop.example.com", "*.shop.example.com"]
    dns_authorizations = [google_certificate_manager_dns_authorization.shop.id]
  }
}

resource "google_certificate_manager_certificate_map" "shop" {
  name = "shop"
}

resource "google_certificate_manager_certificate_map_entry" "wildcard" {
  name         = "wildcard"
  map          = google_certificate_manager_certificate_map.shop.name
  hostname     = "*.shop.example.com"
  certificates = [google_certificate_manager_certificate.wildcard.id]
}

# Serverless VPC Access: Cloud Run and functions reach the VPC through it.
resource "google_vpc_access_connector" "apps" {
  name          = "apps"
  network       = google_compute_network.vpc.name
  ip_cidr_range = "10.8.0.0/28"
}

# Network Connectivity: lets Memorystore create Private Service Connect
# endpoints in the psc subnet.
resource "google_network_connectivity_service_connection_policy" "redis" {
  name          = "redis"
  location      = "europe-west1"
  service_class = "gcp-memorystore-redis"
  network       = google_compute_network.vpc.id
  psc_config {
    subnetworks = [google_compute_subnetwork.psc.id]
  }
}

output "acme_record" {
  value = google_certificate_manager_dns_authorization.shop.dns_resource_record[0].name
}

output "connector_state" {
  value = google_vpc_access_connector.apps.state
}

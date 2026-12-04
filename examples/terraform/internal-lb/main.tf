# An internal Application Load Balancer in front of a Cloud Run service: the
# regional chain, a proxy-only subnet, a self-managed certificate and an SSL
# policy, plus the health checks and global SSL policy a real config has
# beside it. Nothing in it is specific to gcp-local.
terraform {
  required_providers {
    google = { source = "hashicorp/google" }
    tls    = { source = "hashicorp/tls" }
  }
}

provider "google" {
  project = "my-project"
  region  = "europe-west1"
}

resource "google_compute_network" "vpc" {
  name                    = "internal"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "apps" {
  name          = "apps"
  network       = google_compute_network.vpc.id
  ip_cidr_range = "10.20.0.0/24"
}

# Internal Application Load Balancers run their proxies in this subnet.
resource "google_compute_subnetwork" "proxy_only" {
  name          = "proxy-only"
  network       = google_compute_network.vpc.id
  ip_cidr_range = "10.20.8.0/23"
  purpose       = "REGIONAL_MANAGED_PROXY"
  role          = "ACTIVE"
}

resource "google_compute_region_network_endpoint_group" "api" {
  name                  = "internal-api"
  region                = "europe-west1"
  network_endpoint_type = "SERVERLESS"
  cloud_run {
    service = "api"
  }
}

resource "google_compute_region_backend_service" "api" {
  name                  = "internal-api"
  protocol              = "HTTPS"
  load_balancing_scheme = "INTERNAL_MANAGED"
  backend {
    group           = google_compute_region_network_endpoint_group.api.id
    balancing_mode  = "UTILIZATION"
    capacity_scaler = 1
  }
}

resource "google_compute_region_url_map" "api" {
  name            = "internal-api"
  default_service = google_compute_region_backend_service.api.id
}

resource "tls_private_key" "api" {
  algorithm = "RSA"
}

resource "tls_self_signed_cert" "api" {
  private_key_pem       = tls_private_key.api.private_key_pem
  validity_period_hours = 24 * 365
  dns_names             = ["api.internal.example.com"]
  allowed_uses          = ["server_auth"]
  subject {
    common_name = "api.internal.example.com"
  }
}

resource "google_compute_region_ssl_certificate" "api" {
  name        = "internal-api"
  certificate = tls_self_signed_cert.api.cert_pem
  private_key = tls_private_key.api.private_key_pem
}

resource "google_compute_region_ssl_policy" "modern" {
  name            = "internal-modern"
  profile         = "MODERN"
  min_tls_version = "TLS_1_2"
}

resource "google_compute_region_target_https_proxy" "api" {
  name             = "internal-api"
  url_map          = google_compute_region_url_map.api.id
  ssl_certificates = [google_compute_region_ssl_certificate.api.id]
  ssl_policy       = google_compute_region_ssl_policy.modern.id
}

resource "google_compute_address" "api" {
  name         = "internal-api"
  address_type = "INTERNAL"
  subnetwork   = google_compute_subnetwork.apps.id
}

resource "google_compute_forwarding_rule" "api" {
  name                  = "internal-api"
  load_balancing_scheme = "INTERNAL_MANAGED"
  network               = google_compute_network.vpc.id
  subnetwork            = google_compute_subnetwork.apps.id
  ip_address            = google_compute_address.api.id
  port_range            = "443"
  target                = google_compute_region_target_https_proxy.api.id
  depends_on            = [google_compute_subnetwork.proxy_only]
}

# Not attached to the serverless backend (Google refuses health checks
# there); a config keeps them for its other backends.
resource "google_compute_health_check" "http" {
  name = "http-basic"
  http_health_check {
    port         = 8080
    request_path = "/healthz"
  }
}

resource "google_compute_region_health_check" "http" {
  name = "internal-http"
  http_health_check {
    port_specification = "USE_SERVING_PORT"
  }
}

resource "google_compute_ssl_policy" "restricted" {
  name            = "external-restricted"
  profile         = "RESTRICTED"
  min_tls_version = "TLS_1_2"
}

output "internal_ip" {
  value = google_compute_forwarding_rule.api.ip_address
}

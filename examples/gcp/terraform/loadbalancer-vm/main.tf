terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
    tls = {
      source = "hashicorp/tls"
    }
  }
}

provider "google" {
  project = "my-project"
  region  = "europe-west1"
  zone    = "europe-west1-b"
}

resource "google_compute_instance_group" "web" {
  name = "lb-vm-group"
  named_port {
    name = "http"
    port = 80
  }
}

resource "google_compute_health_check" "web" {
  name = "lb-vm-health"
  http_health_check {
    port_specification = "USE_SERVING_PORT"
    request_path       = "/health"
  }
}

resource "google_compute_backend_service" "web" {
  name                    = "lb-vm-backend"
  load_balancing_scheme   = "EXTERNAL_MANAGED"
  protocol                = "HTTP"
  port_name               = "http"
  health_checks           = [google_compute_health_check.web.id]
  session_affinity        = "GENERATED_COOKIE"
  affinity_cookie_ttl_sec = 60
  locality_lb_policy      = "RING_HASH"

  backend {
    group                 = google_compute_instance_group.web.self_link
    balancing_mode        = "RATE"
    max_rate_per_instance = 10
    capacity_scaler       = 1
  }
}

resource "google_compute_url_map" "web" {
  name            = "lb-vm-web"
  default_service = google_compute_backend_service.web.id
  host_rule {
    hosts        = ["localhost"]
    path_matcher = "web"
  }
  path_matcher {
    name            = "web"
    default_service = google_compute_backend_service.web.id

    route_rules {
      priority = 1
      service  = google_compute_backend_service.web.id

      match_rules {
        path_template_match = "/{tenant=*}/items/{item=**}"
      }
      route_action {
        url_rewrite {
          path_template_rewrite = "/inventory/{item}"
        }
        retry_policy {
          num_retries      = 1
          retry_conditions = ["gateway-error"]
          per_try_timeout {
            seconds = 2
          }
        }
        cors_policy {
          allow_origins = ["https://shop.example.com"]
          allow_methods = ["GET", "OPTIONS"]
          allow_headers = ["Content-Type"]
          max_age       = 60
        }
      }
    }
  }
}

resource "tls_private_key" "web" {
  algorithm   = "ECDSA"
  ecdsa_curve = "P256"
}

resource "tls_self_signed_cert" "web" {
  private_key_pem       = tls_private_key.web.private_key_pem
  dns_names             = ["localhost"]
  validity_period_hours = 720
  allowed_uses          = ["digital_signature", "server_auth"]
  subject {
    common_name = "localhost"
  }
}

resource "google_compute_ssl_certificate" "web" {
  name        = "lb-vm-cert"
  certificate = tls_self_signed_cert.web.cert_pem
  private_key = tls_private_key.web.private_key_pem
}

resource "google_compute_target_https_proxy" "web" {
  name             = "lb-vm-proxy"
  url_map          = google_compute_url_map.web.id
  ssl_certificates = [google_compute_ssl_certificate.web.id]
}

resource "google_compute_global_forwarding_rule" "web" {
  name                  = "lb-vm-https"
  target                = google_compute_target_https_proxy.web.id
  port_range            = "443"
  load_balancing_scheme = "EXTERNAL_MANAGED"
}

output "certificate" {
  value = replace(tls_self_signed_cert.web.cert_pem, "\n", "|")
}

resource "google_compute_network" "internal" {
  name                    = "lb-vm-network"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "frontend" {
  name          = "lb-vm-subnet"
  network       = google_compute_network.internal.id
  ip_cidr_range = "10.20.0.0/24"
}

resource "google_compute_subnetwork" "proxy" {
  name          = "lb-vm-proxy-only"
  network       = google_compute_network.internal.id
  ip_cidr_range = "10.21.0.0/24"
  purpose       = "REGIONAL_MANAGED_PROXY"
  role          = "ACTIVE"
}

resource "google_compute_region_health_check" "web" {
  name = "lb-vm-regional-health"
  tcp_health_check {
    port = 80
  }
}

resource "google_compute_region_backend_service" "internal" {
  name                  = "lb-vm-internal"
  load_balancing_scheme = "INTERNAL_MANAGED"
  protocol              = "HTTP"
  port_name             = "http"
  health_checks         = [google_compute_region_health_check.web.id]
  backend {
    group          = google_compute_instance_group.web.self_link
    balancing_mode = "UTILIZATION"
  }
}

resource "google_compute_region_url_map" "internal" {
  name            = "lb-vm-internal"
  default_service = google_compute_region_backend_service.internal.id
}

resource "google_compute_region_target_http_proxy" "internal" {
  name    = "lb-vm-internal"
  url_map = google_compute_region_url_map.internal.id
}

resource "google_compute_forwarding_rule" "internal" {
  name                  = "lb-vm-internal"
  load_balancing_scheme = "INTERNAL_MANAGED"
  target                = google_compute_region_target_http_proxy.internal.id
  network               = google_compute_network.internal.id
  subnetwork            = google_compute_subnetwork.frontend.id
  port_range            = "80"
  depends_on            = [google_compute_subnetwork.proxy]
}

resource "google_compute_backend_service" "tcp" {
  name                  = "lb-vm-tcp"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "TCP"
  port_name             = "http"
  health_checks         = [google_compute_health_check.web.id]
  backend {
    group          = google_compute_instance_group.web.self_link
    balancing_mode = "CONNECTION"
  }
}

resource "google_compute_target_tcp_proxy" "tcp" {
  name            = "lb-vm-tcp"
  backend_service = google_compute_backend_service.tcp.id
}

resource "google_compute_global_forwarding_rule" "tcp" {
  name                  = "lb-vm-tcp"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  target                = google_compute_target_tcp_proxy.tcp.id
  port_range            = "80"
}

resource "google_compute_region_backend_service" "passthrough" {
  name                  = "lb-vm-passthrough"
  load_balancing_scheme = "EXTERNAL"
  protocol              = "TCP"
  health_checks         = [google_compute_region_health_check.web.id]
  backend {
    group          = google_compute_instance_group.web.self_link
    balancing_mode = "CONNECTION"
  }
}

resource "google_compute_forwarding_rule" "passthrough" {
  name                  = "lb-vm-passthrough"
  load_balancing_scheme = "EXTERNAL"
  backend_service       = google_compute_region_backend_service.passthrough.id
  ports                 = ["80"]
}

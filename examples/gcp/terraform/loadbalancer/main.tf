# An ordinary GCP config for an external Application Load Balancer: a
# website bucket at /, a Cloud Run API at /api/, HTTPS with a managed
# certificate, and HTTP redirected to HTTPS. Nothing in it knows about
# gcp-local. `stackyard gcp terraform apply` builds it in the emulator (with
# Docker, for the Cloud Run service), and each forwarding rule gets a port on
# localhost: `stackyard gcp status` lists them.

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

variable "domain" {
  type    = string
  default = "shop.example.com"
}

provider "google" {
  project = var.project
  region  = "europe-west1"
}

# ---- The website ----

resource "google_storage_bucket" "site" {
  name                        = "${var.project}-site"
  location                    = "EU"
  uniform_bucket_level_access = true
  force_destroy               = true

  website {
    main_page_suffix = "index.html"
    not_found_page   = "404.html"
  }
}

resource "google_storage_bucket_object" "index" {
  bucket       = google_storage_bucket.site.name
  name         = "index.html"
  content      = "<h1>Shop</h1>"
  content_type = "text/html"
}

resource "google_storage_bucket_object" "not_found" {
  bucket       = google_storage_bucket.site.name
  name         = "404.html"
  content      = "<h1>Not here</h1>"
  content_type = "text/html"
}

resource "google_compute_backend_bucket" "site" {
  name        = "site"
  bucket_name = google_storage_bucket.site.name
  enable_cdn  = true
  cdn_policy {
    cache_mode  = "FORCE_CACHE_ALL"
    default_ttl = 300
  }
}

# ---- The API ----

resource "google_cloud_run_v2_service" "api" {
  name                = "api"
  location            = "europe-west1"
  deletion_protection = false
  ingress             = "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"

  template {
    containers {
      image = "us-docker.pkg.dev/cloudrun/container/hello"
    }
  }
}

resource "google_cloud_run_v2_service_iam_member" "public" {
  name     = google_cloud_run_v2_service.api.name
  location = google_cloud_run_v2_service.api.location
  role     = "roles/run.invoker"
  member   = "allUsers"
}

resource "google_compute_region_network_endpoint_group" "api" {
  name                  = "api"
  region                = "europe-west1"
  network_endpoint_type = "SERVERLESS"
  cloud_run {
    service = google_cloud_run_v2_service.api.name
  }
}

resource "google_compute_backend_service" "api" {
  name                  = "api"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "HTTPS"
  security_policy       = google_compute_security_policy.api.id

  backend {
    group = google_compute_region_network_endpoint_group.api.id
  }
}

# ---- Routing ----

resource "google_compute_url_map" "web" {
  name            = "web"
  default_service = google_compute_backend_bucket.site.id

  host_rule {
    hosts        = [var.domain]
    path_matcher = "shop"
  }

  path_matcher {
    name            = "shop"
    default_service = google_compute_backend_bucket.site.id

    path_rule {
      paths   = ["/private/*"]
      service = google_compute_backend_service.private_api.id
    }

    path_rule {
      paths   = ["/api/*"]
      service = google_compute_backend_service.api.id
      route_action {
        url_rewrite {
          path_prefix_rewrite = "/"
        }
      }
    }
  }
}

resource "google_compute_global_address" "web" {
  name = "web"
}

# Named after its domain, and created before the old one is deleted: a
# certificate a proxy uses can't be deleted, so a new domain needs a new
# certificate first.
resource "google_compute_managed_ssl_certificate" "web" {
  name = "web-${replace(var.domain, ".", "-")}"
  managed {
    domains = [var.domain]
  }
  lifecycle {
    create_before_destroy = true
  }
}

resource "google_compute_target_https_proxy" "web" {
  name             = "web"
  url_map          = google_compute_url_map.web.id
  ssl_certificates = [google_compute_managed_ssl_certificate.web.id]
}

resource "google_compute_global_forwarding_rule" "https" {
  name                  = "web-https"
  target                = google_compute_target_https_proxy.web.id
  ip_address            = google_compute_global_address.web.id
  port_range            = "443"
  load_balancing_scheme = "EXTERNAL_MANAGED"
}

# ---- HTTP to HTTPS ----

resource "google_compute_url_map" "redirect" {
  name = "web-redirect"
  default_url_redirect {
    https_redirect = true
    strip_query    = false
  }
}

resource "google_compute_target_http_proxy" "redirect" {
  name    = "web-redirect"
  url_map = google_compute_url_map.redirect.id
}

resource "google_compute_global_forwarding_rule" "http" {
  name                  = "web-http"
  target                = google_compute_target_http_proxy.redirect.id
  ip_address            = google_compute_global_address.web.id
  port_range            = "80"
  load_balancing_scheme = "EXTERNAL_MANAGED"
}

output "ip_address" {
  value = google_compute_global_address.web.address
}

resource "google_compute_security_policy" "api" {
  name = "api"
  rule {
    action   = "deny(403)"
    priority = 1000
    match {
      expr {
        expression = "request.path == '/api/blocked'"
      }
    }
  }
  rule {
    action   = "allow"
    priority = 2147483647
    match {
      versioned_expr = "SRC_IPS_V1"
      config {
        src_ip_ranges = ["*"]
      }
    }
  }
}

resource "google_compute_backend_service" "private_api" {
  name                  = "private-api"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "HTTPS"

  backend {
    group = google_compute_region_network_endpoint_group.api.id
  }

  iap {
    enabled = true
  }
}

resource "google_iap_web_backend_service_iam_member" "private_api" {
  web_backend_service = google_compute_backend_service.private_api.name
  role                = "roles/iap.httpsResourceAccessor"
  member              = "user:developer@example.com"
}

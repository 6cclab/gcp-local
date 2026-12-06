# A public DNSSEC zone, a VPC with private and forwarding zones,
# weighted records, a DNS policy, and response policy rules.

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

resource "google_compute_network" "main" {
  name                    = "main"
  auto_create_subnetworks = false
}

resource "google_dns_managed_zone" "public" {
  name        = "example-com"
  dns_name    = "example.com."
  description = "Public zone for example.com"
  labels      = { team = "platform" }

  dnssec_config {
    state = "on"
  }
}

resource "google_dns_managed_zone" "private" {
  name        = "corp-internal"
  dns_name    = "corp.internal."
  description = "Internal names"
  visibility  = "private"

  private_visibility_config {
    networks {
      network_url = google_compute_network.main.id
    }
  }
}

resource "google_dns_record_set" "www" {
  managed_zone = google_dns_managed_zone.public.name
  name         = "www.example.com."
  type         = "A"
  ttl          = 300
  rrdatas      = ["192.0.2.10", "192.0.2.11"]
}

resource "google_dns_record_set" "ipv6" {
  managed_zone = google_dns_managed_zone.public.name
  name         = "www.example.com."
  type         = "AAAA"
  ttl          = 300
  rrdatas      = ["2001:db8::10"]
}

resource "google_dns_record_set" "app" {
  managed_zone = google_dns_managed_zone.public.name
  name         = "app.example.com."
  type         = "CNAME"
  ttl          = 60
  rrdatas      = [google_dns_record_set.www.name]
}

resource "google_dns_record_set" "mail" {
  managed_zone = google_dns_managed_zone.public.name
  name         = google_dns_managed_zone.public.dns_name
  type         = "MX"
  ttl          = 3600
  rrdatas      = ["10 mail.example.com.", "20 mail2.example.com."]
}

resource "google_dns_record_set" "spf" {
  managed_zone = google_dns_managed_zone.public.name
  name         = google_dns_managed_zone.public.dns_name
  type         = "TXT"
  ttl          = 300
  rrdatas      = ["\"v=spf1 include:_spf.example.com ~all\""]
}

resource "google_dns_record_set" "sip" {
  managed_zone = google_dns_managed_zone.public.name
  name         = "_sip._tcp.example.com."
  type         = "SRV"
  ttl          = 300
  rrdatas      = ["10 60 5060 sip.example.com."]
}

resource "google_dns_record_set" "caa" {
  managed_zone = google_dns_managed_zone.public.name
  name         = google_dns_managed_zone.public.dns_name
  type         = "CAA"
  ttl          = 3600
  rrdatas      = ["0 issue \"letsencrypt.org\""]
}

resource "google_dns_record_set" "db" {
  managed_zone = google_dns_managed_zone.private.name
  name         = "db.corp.internal."
  type         = "A"
  ttl          = 60
  rrdatas      = ["10.10.0.5"]
}

resource "google_dns_policy" "inbound" {
  name                      = "inbound-forwarding"
  description               = "Lets on-premises hosts resolve private names"
  enable_inbound_forwarding = true
  enable_logging            = true

  networks {
    network_url = google_compute_network.main.id
  }
}

resource "google_dns_response_policy" "blocklist" {
  response_policy_name = "blocklist"
  description          = "Local answers for names we don't want to resolve"

  networks {
    network_url = google_compute_network.main.id
  }
}

resource "google_dns_response_policy_rule" "ads" {
  response_policy = google_dns_response_policy.blocklist.response_policy_name
  rule_name       = "block-ads"
  dns_name        = "ads.example.net."

  local_data {
    local_datas {
      name    = "ads.example.net."
      type    = "A"
      ttl     = 300
      rrdatas = ["0.0.0.0"]
    }
  }
}

resource "google_dns_response_policy_rule" "redirect" {
  response_policy = google_dns_response_policy.blocklist.response_policy_name
  rule_name       = "redirect-tracker"
  dns_name        = "tracker.example.net."

  local_data {
    local_datas {
      name    = "tracker.example.net."
      type    = "CNAME"
      ttl     = 300
      rrdatas = ["sinkhole.example.net."]
    }
  }
}

output "public_name_servers" {
  value = join(",", google_dns_managed_zone.public.name_servers)
}

resource "google_dns_record_set" "weighted" {
  managed_zone = google_dns_managed_zone.public.name
  name         = "weighted.example.com."
  type         = "A"
  ttl          = 60

  routing_policy {
    wrr {
      weight  = 80
      rrdatas = ["192.0.2.20"]
    }
    wrr {
      weight  = 20
      rrdatas = ["192.0.2.21"]
    }
  }
}

resource "google_dns_managed_zone" "forwarding" {
  name        = "forwarded-internal"
  dns_name    = "forwarded.internal."
  description = "Send queries to an internal DNS server"
  visibility  = "private"

  private_visibility_config {
    networks {
      network_url = google_compute_network.main.id
    }
  }

  forwarding_config {
    target_name_servers {
      ipv4_address = "10.10.0.53"
    }
  }
}

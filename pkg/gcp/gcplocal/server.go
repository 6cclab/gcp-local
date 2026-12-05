package gcplocal

// HealthPath is answered by every service server; `gcp-local status` probes it.
const HealthPath = "/_gcp-local/health"

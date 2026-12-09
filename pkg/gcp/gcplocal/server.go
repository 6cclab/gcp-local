package gcplocal

// HealthPath is answered by every service server; `stackyard gcp status` probes it.
const HealthPath = "/_gcp-local/health"

package gcplocal

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/6cclab/stackyard/pkg/local"
)

// RunStatePath is where stackyard gcp start records its local.RunState: gcp-local.pid in Home.
func RunStatePath() string {
	return filepath.Join(Home(), "gcp-local.pid")
}

// ReadRunState returns nil, without an error, when there is no run state:
// gcp-local isn't running, or was stopped without cleaning up.
func ReadRunState() (*local.RunState, error) {
	return local.ReadRunState(RunStatePath())
}

// WriteRunState records rs.
func WriteRunState(rs local.RunState) error {
	return local.WriteRunState(RunStatePath(), rs)
}

// RemoveRunState deletes the run state, if any.
func RemoveRunState() {
	os.Remove(RunStatePath())
}

// emulatorHostEnv names the variable each client library reads to find a
// service's emulator, where one exists.
var emulatorHostEnv = map[string]string{
	"storage":   "STORAGE_EMULATOR_HOST",
	"pubsub":    "PUBSUB_EMULATOR_HOST",
	"firestore": "FIRESTORE_EMULATOR_HOST",
	"spanner":   "SPANNER_EMULATOR_HOST",
	"bigtable":  "BIGTABLE_EMULATOR_HOST",
	"datastore": "DATASTORE_EMULATOR_HOST",
	"database":  "FIREBASE_DATABASE_EMULATOR_HOST",
	"auth":      "FIREBASE_AUTH_EMULATOR_HOST",
	"bigquery":  "BIGQUERY_EMULATOR_HOST", // read by the Python and Node.js clients; Go takes option.WithEndpoint
}

// gcloudAPIs maps gcloud's api_endpoint_overrides properties to the service
// that serves the API and the path gcloud expects under the service's URL
// (the API's base URL in gcloud's generated clients: the host for most, a
// versioned path for storage, compute and dns).
var gcloudAPIs = []struct{ property, service, path string }{
	{"storage", "storage", "/storage/v1/"},
	{"run", "run", "/"},
	{"cloudbuild", "gateway", "/cloudbuild/"},
	{"pubsub", "pubsub", "/"},
	{"cloudfunctions", "functions", "/"},
	{"iam", "iam", "/"},
	{"secretmanager", "secretmanager", "/"},
	{"firestore", "firestore", "/"},
	{"compute", "compute", "/compute/v1/"},
	{"cloudtasks", "tasks", "/"},
	{"cloudscheduler", "scheduler", "/"},
	{"cloudkms", "kms", "/"},
	{"artifactregistry", "artifactregistry", "/"},
	{"eventarc", "eventarc", "/"},
	{"workflows", "workflows", "/"},
	{"workflowexecutions", "workflows", "/"},
	{"logging", "logging", "/"},
	{"monitoring", "monitoring", "/"},
	{"dns", "dns", "/dns/v1/"},
	{"redis", "redis", "/"},
	{"sql", "sql", "/"},
	{"alloydb", "alloydb", "/"},
	{"container", "gke", "/"},
	{"spanner", "spanner", "/"},
	{"bigtableadmin", "bigtable", "/"},
	{"cloudresourcemanager", "gateway", "/resource_manager/"},
	{"serviceusage", "gateway", "/service_usage/"},
}

// GcloudOverrides are the variables that send gcloud's calls to the running
// services (CLOUDSDK_API_ENDPOINT_OVERRIDES_<API>), as variable and value
// pairs.
func GcloudOverrides(rs *local.RunState) [][2]string {
	var out [][2]string
	for _, a := range gcloudAPIs {
		if u := rs.URL(a.service); u != "" {
			out = append(out, [2]string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_" + strings.ToUpper(a.property), strings.TrimSuffix(u, "/") + a.path})
		}
	}
	// Modern gcloud honors the Run endpoint override in regional-preferred mode.
	if rs.URL("run") != "" {
		out = append(out, [2]string{"CLOUDSDK_REGIONAL_ENDPOINT_MODE", "regional-preferred"})
	}
	return out
}

// EmulatorHost is the variable and value that point client libraries at a
// service running at baseURL (http://host:port). Cloud Storage's and
// BigQuery's take the URL: the Node.js clients read a bare host:port as
// https (BigQuery's Python client needs the scheme too). Pub/Sub's,
// Firestore's, Bigtable's and Datastore's take host:port, as their gRPC clients expect.
func EmulatorHost(service, baseURL string) (variable, value string, ok bool) {
	variable, ok = emulatorHostEnv[service]
	if !ok {
		return "", "", false
	}
	if service == "storage" || service == "bigquery" {
		return variable, baseURL, true
	}
	return variable, strings.TrimPrefix(baseURL, "http://"), true
}

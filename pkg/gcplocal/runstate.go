package gcplocal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// RunState is what `gcp-local start` records while it runs, in
// RunStatePath: its pid and the base URL of each service, in start order.
// The CLI and the client package read it to find the running services.
type RunState struct {
	PID      int              `json:"pid"`
	Services []RunningService `json:"services"`
}

// RunningService is one service of a running gcp-local.
type RunningService struct {
	Name string `json:"name"`
	URL  string `json:"url"` // http://host:port
}

// URL returns a running service's base URL, or "" if it isn't running.
func (rs *RunState) URL(service string) string {
	for _, s := range rs.Services {
		if s.Name == service {
			return s.URL
		}
	}
	return ""
}

// RunStatePath is where the run state is written: gcp-local.pid in Home.
func RunStatePath() string {
	return filepath.Join(Home(), "gcp-local.pid")
}

// ReadRunState returns nil, without an error, when there is no run state:
// gcp-local isn't running, or was stopped without cleaning up.
func ReadRunState() (*RunState, error) {
	return ReadRunStateFile(RunStatePath())
}

// ReadRunStateFile reads a run state from path, returning nil without an
// error when there is none.
func ReadRunStateFile(path string) (*RunState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rs RunState
	if err := json.Unmarshal(data, &rs); err != nil {
		return nil, err
	}
	return &rs, nil
}

// WriteRunState records rs.
func WriteRunState(rs RunState) error {
	return WriteRunStateFile(RunStatePath(), rs)
}

// WriteRunStateFile records rs at path.
func WriteRunStateFile(path string, rs RunState) error {
	data, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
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
	"bigquery":  "BIGQUERY_EMULATOR_HOST", // read by the Python and Node.js clients; Go takes option.WithEndpoint
}

// gcloudAPIs maps gcloud's api_endpoint_overrides properties to the service
// that serves the API and the path gcloud expects under the service's URL
// (the API's base URL in gcloud's generated clients: the host for most, a
// versioned path for storage, compute and dns). Each was checked with real
// gcloud commands. Cloud Run isn't here: gcloud uses Cloud Run's v1 API, on
// a regional host, and gcp-local serves v2.
var gcloudAPIs = []struct{ property, service, path string }{
	{"storage", "storage", "/storage/v1/"},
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
	{"spanner", "spanner", "/"},
	{"bigtableadmin", "bigtable", "/"},
	{"cloudresourcemanager", "gateway", "/resource_manager/"},
	{"serviceusage", "gateway", "/service_usage/"},
}

// GcloudOverrides are the variables that send gcloud's calls to the running
// services (CLOUDSDK_API_ENDPOINT_OVERRIDES_<API>), as variable and value
// pairs.
func (rs *RunState) GcloudOverrides() [][2]string {
	var out [][2]string
	for _, a := range gcloudAPIs {
		if u := rs.URL(a.service); u != "" {
			out = append(out, [2]string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_" + strings.ToUpper(a.property), strings.TrimSuffix(u, "/") + a.path})
		}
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

package localstack

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// RunState is what `local-stack start` records while it runs, in
// RunStatePath: its pid and the base URL of each service, in start order.
// The CLI and the client package read it to find the running services.
type RunState struct {
	PID      int              `json:"pid"`
	Services []RunningService `json:"services"`
}

// RunningService is one service of a running local-stack.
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

// RunStatePath is where the run state is written: local-stack.pid in Home.
func RunStatePath() string {
	return filepath.Join(Home(), "local-stack.pid")
}

// ReadRunState returns nil, without an error, when there is no run state:
// local-stack isn't running, or was stopped without cleaning up.
func ReadRunState() (*RunState, error) {
	data, err := os.ReadFile(RunStatePath())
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
	data, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(RunStatePath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(RunStatePath(), data, 0o644)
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
}

// EmulatorHost is the variable and value that point client libraries at a
// service running at baseURL (http://host:port). Cloud Storage's takes the
// URL: the Node.js client reads a bare host:port as https. Pub/Sub's,
// Firestore's, Bigtable's and Datastore's take host:port, as their gRPC clients expect.
func EmulatorHost(service, baseURL string) (variable, value string, ok bool) {
	variable, ok = emulatorHostEnv[service]
	if !ok {
		return "", "", false
	}
	if service == "storage" {
		return variable, baseURL, true
	}
	return variable, strings.TrimPrefix(baseURL, "http://"), true
}

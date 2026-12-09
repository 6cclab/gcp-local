package gcplocal

// What a client of a running gcp-local needs: whether it runs, and the
// variables that point client libraries and gcloud at it. The CLI and the
// MCP server (in either binary) use these.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/6cclab/stackyard/pkg/local"
)

// GcloudTokenFile is the access token gcloud is given: a placeholder, so
// gcloud never sends your own credentials, and a call gcp-local doesn't take
// is refused by Google instead of acting as you.
const GcloudTokenFile = "gcloud-token"

var healthClient = &http.Client{Timeout: time.Second}

// Probe fetches a service's health. ok is false when it doesn't answer.
func Probe(baseURL string) (local.Health, bool) {
	var h local.Health
	res, err := healthClient.Get(baseURL + HealthPath)
	if err != nil {
		return h, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&h) != nil {
		return h, false
	}
	return h, true
}

// Running reports whether rs belongs to a live gcp-local: one of its services
// answers health checks with the recorded pid. A pid alone isn't enough,
// since the OS may have reused it for another process.
func Running(rs *local.RunState) bool {
	if rs == nil {
		return false
	}
	for _, s := range rs.Services {
		if h, ok := Probe(s.URL); ok && h.PID == rs.PID {
			return true
		}
	}
	return false
}

// WriteGcloudToken writes the placeholder token file gcloud is pointed at.
func WriteGcloudToken() error {
	return os.WriteFile(filepath.Join(Home(), GcloudTokenFile), []byte("gcp-local\n"), 0o600)
}

// EnvVars are the variables `stackyard gcp env` sets, as name and value pairs.
// It refuses a run state that points a service anywhere but this machine.
func EnvVars(cfg *Config, rs *local.RunState) ([][2]string, error) {
	if err := CheckLocal(rs); err != nil {
		return nil, err
	}
	token := filepath.Join(Home(), GcloudTokenFile)
	vars := [][2]string{}
	for _, s := range rs.Services {
		if v, value, ok := EmulatorHost(s.Name, s.URL); ok {
			vars = append(vars, [2]string{v, value})
		}
	}
	vars = append(vars, [2]string{"CLOUDSDK_CORE_PROJECT", cfg.DefaultProject}, [2]string{"CLOUDSDK_AUTH_ACCESS_TOKEN_FILE", token})
	return append(vars, GcloudOverrides(rs)...), nil
}

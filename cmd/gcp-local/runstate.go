package main

import (
	"encoding/json"
	"net/http"
	"time"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/local"
)

// runState is the run state (see local.RunState), with the checks the
// CLI makes on it.
type runState struct{ local.RunState }

func runStatePath() string { return gcplocal.RunStatePath() }

func writeRunState(rs runState) error { return gcplocal.WriteRunState(rs.RunState) }

func removeRunState() { gcplocal.RemoveRunState() }

// readRunState returns nil when there is no run state file.
func readRunState() (*runState, error) {
	rs, err := gcplocal.ReadRunState()
	if rs == nil || err != nil {
		return nil, err
	}
	return &runState{*rs}, nil
}

var healthClient = &http.Client{Timeout: time.Second}

// probe fetches a service's health. ok is false when it doesn't answer.
func probe(baseURL string) (local.Health, bool) {
	var h local.Health
	res, err := healthClient.Get(baseURL + gcplocal.HealthPath)
	if err != nil {
		return h, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&h) != nil {
		return h, false
	}
	return h, true
}

// running reports whether the run state belongs to a live gcp-local: one of
// its services answers health checks with the recorded pid. A pid alone isn't
// enough, since the OS may have reused it for another process.
func (rs *runState) running() bool {
	if rs == nil {
		return false
	}
	for _, s := range rs.Services {
		if h, ok := probe(s.URL); ok && h.PID == rs.PID {
			return true
		}
	}
	return false
}

// serviceURLs maps each running service to its base URL.
func (rs *runState) serviceURLs() map[string]string {
	urls := map[string]string{}
	for _, s := range rs.Services {
		urls[s.Name] = s.URL
	}
	return urls
}

// emulatorEnv is the environment that points client libraries and tools at the
// running services: STORAGE_EMULATOR_HOST and the like.
func (rs *runState) emulatorEnv() []string {
	var env []string
	for _, s := range rs.Services {
		if variable, value, ok := gcplocal.EmulatorHost(s.Name, s.URL); ok {
			env = append(env, variable+"="+value)
		}
	}
	return env
}

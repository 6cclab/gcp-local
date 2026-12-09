package gcp

import (
	"net/http"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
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
func probe(baseURL string) (local.Health, bool) { return gcplocal.Probe(baseURL) }

// running reports whether the run state belongs to a live gcp-local (see
// gcplocal.Running).
func (rs *runState) running() bool { return rs != nil && gcplocal.Running(&rs.RunState) }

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

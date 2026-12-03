package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"local-stack/pkg/localstack"
)

// runState is written by `start` while it runs: its pid and the base URL of each
// service it serves, in start order.
type runState struct {
	PID      int            `json:"pid"`
	Services []runningEntry `json:"services"`
}

type runningEntry struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

func runStatePath() string {
	return filepath.Join(localstack.Home(), "local-stack.pid")
}

func writeRunState(rs runState) error {
	data, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(runStatePath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(runStatePath(), data, 0o644)
}

// readRunState returns nil when there is no run state file.
func readRunState() (*runState, error) {
	data, err := os.ReadFile(runStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rs runState
	if err := json.Unmarshal(data, &rs); err != nil {
		return nil, err
	}
	return &rs, nil
}

func removeRunState() {
	os.Remove(runStatePath())
}

var healthClient = &http.Client{Timeout: time.Second}

// probe fetches a service's health. ok is false when it doesn't answer.
func probe(baseURL string) (localstack.Health, bool) {
	var h localstack.Health
	res, err := healthClient.Get(baseURL + localstack.HealthPath)
	if err != nil {
		return h, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&h) != nil {
		return h, false
	}
	return h, true
}

// running reports whether the run state belongs to a live local-stack: one of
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
		if name, ok := emulatorHostEnv[s.Name]; ok {
			env = append(env, name+"="+strings.TrimPrefix(s.URL, "http://"))
		}
	}
	return env
}

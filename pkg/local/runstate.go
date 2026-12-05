package local

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// RunState is what a running tool records in its home: its pid and the base
// URL of each service, in start order. Its commands, its client helpers and
// the other tool's console read it to find the running services.
type RunState struct {
	PID      int              `json:"pid"`
	Services []RunningService `json:"services"`
}

// RunningService is one service of a running tool.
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

// ReadRunState reads the run state at path. It returns nil, without an
// error, when there is none: the tool isn't running, or was stopped without
// cleaning up.
func ReadRunState(path string) (*RunState, error) {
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

// WriteRunState records rs at path.
func WriteRunState(path string, rs RunState) error {
	data, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

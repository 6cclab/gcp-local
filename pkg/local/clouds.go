package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Clouds are stackyard's parts, in the order the console lists them:
// gcp-local, aws-local and github-local.
var Clouds = []string{"gcp", "aws", "github"}

// EnvStackyardHome overrides where stackyard's own config lives.
const EnvStackyardHome = "STACKYARD_HOME"

// StackyardHome is $STACKYARD_HOME, or ~/.stackyard. It holds config.json;
// each cloud keeps its own state in its own home (~/.gcp-local and so on).
func StackyardHome() string {
	if h := os.Getenv(EnvStackyardHome); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".stackyard"
	}
	return filepath.Join(home, ".stackyard")
}

// StackyardConfig is ~/.stackyard/config.json.
type StackyardConfig struct {
	// Clouds are the ones turned on: what `stackyard start` starts, and
	// what the console lists while they're stopped. Only gcp by default.
	Clouds []string `json:"clouds"`
}

// On says whether cloud is turned on.
func (c StackyardConfig) On(cloud string) bool { return slices.Contains(c.Clouds, cloud) }

// ParseClouds reads a list like "gcp,aws": each a known cloud, once, in
// the order Clouds lists them.
func ParseClouds(list string) ([]string, error) {
	var asked []string
	for name := range strings.SplitSeq(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !slices.Contains(Clouds, name) {
			return nil, fmt.Errorf("unknown cloud %q: use gcp, aws or github", name)
		}
		asked = append(asked, name)
	}
	if len(asked) == 0 {
		return nil, errors.New("name at least one cloud: gcp, aws or github")
	}
	var out []string
	for _, c := range Clouds {
		if slices.Contains(asked, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// ReadStackyardConfig reads the config, or the default (only gcp) when
// there's no file yet.
func ReadStackyardConfig() (StackyardConfig, error) {
	path := filepath.Join(StackyardHome(), "config.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return StackyardConfig{Clouds: []string{"gcp"}}, nil
	}
	if err != nil {
		return StackyardConfig{}, err
	}
	var c StackyardConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return StackyardConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// WriteStackyardConfig saves the config.
func WriteStackyardConfig(c StackyardConfig) error {
	home := StackyardHome()
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(home, "config.json"), append(data, '\n'), 0o644)
}

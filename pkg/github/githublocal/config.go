// Package githublocal holds what github-local's parts share: the config, the
// home and state directories, and the run state.
package githublocal

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultPort is where github-local serves its API, the console and the
// runners' endpoints, unless the config says otherwise. It's clear of
// gcp-local's ports (9000 and up, load balancers from 9100) and aws-local's
// 4566.
const DefaultPort = 9900

// RunnerImage is GitHub's runner image, the one Actions Runner Controller
// runs. Every job runs in a fresh container of it unless the config maps the
// job's runs-on labels to another image.
const RunnerImage = "ghcr.io/actions/actions-runner:2.338.2"

// Paths github-local answers.
const (
	// HealthPath is the health check `stackyard github status` probes.
	HealthPath = "/_github-local/health"
	// ConsolePrefix is where the console is served.
	ConsolePrefix = "/_github-local/"
)

// ServerService is the run state's name for github-local's one server.
const ServerService = "server"

// Environment variables that override the config file.
const (
	EnvHome = "GITHUB_LOCAL_HOME"
	EnvPort = "GITHUB_LOCAL_PORT"
)

// Config is github-local's configuration.
type Config struct {
	Listen   string `json:"listen"`
	Port     int    `json:"port"`
	StateDir string `json:"state_dir"`
	// Runners maps a runs-on label to the image its jobs run in. A job runs
	// in the image of the first of its labels found here, and in
	// RunnerImage when none is.
	Runners map[string]string `json:"runners,omitempty"`
}

// Home is $GITHUB_LOCAL_HOME, or ~/.github-local. It holds config.json, the
// run state and, by default, the state.
func Home() string {
	if h := os.Getenv(EnvHome); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".github-local"
	}
	return filepath.Join(home, ".github-local")
}

// DefaultConfigPath is config.json in Home.
func DefaultConfigPath() string { return filepath.Join(Home(), "config.json") }

// RunStatePath is where `stackyard github start` records its pid and URL.
func RunStatePath() string { return filepath.Join(Home(), "github-local.pid") }

// DefaultConfig is the config with no file.
func DefaultConfig() *Config {
	return &Config{Listen: "localhost", Port: DefaultPort, StateDir: Home()}
}

// LoadConfig reads the config file over the defaults, then the environment.
// A missing file gives the defaults.
func LoadConfig(path string) (*Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read config %s: %w", path, err)
	default:
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if p := os.Getenv(EnvPort); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: want a port number", EnvPort, p)
		}
		cfg.Port = n
	}
	return cfg, cfg.Validate()
}

// Validate checks the values a user can set.
func (c *Config) Validate() error {
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("port %d is out of range", c.Port)
	}
	if c.StateDir == "" {
		return errors.New("state_dir is empty")
	}
	for label, image := range c.Runners {
		if image == "" {
			return fmt.Errorf("runners.%s has no image", label)
		}
	}
	return nil
}

// Image is the image a job with these runs-on labels runs in.
func (c *Config) Image(labels []string) string {
	for _, l := range labels {
		if image := c.Runners[l]; image != "" {
			return image
		}
	}
	return RunnerImage
}

// Addr is the host:port the server listens on.
func (c *Config) Addr() string { return net.JoinHostPort(c.Listen, strconv.Itoa(c.Port)) }

// ReadRunState reads github-local's run state; nil, without an error, when
// it has none.
func ReadRunState() (*local.RunState, error) { return local.ReadRunState(RunStatePath()) }

var healthClient = &http.Client{Timeout: time.Second}

// Running reports whether rs belongs to a live github-local: its server
// answers health checks with the recorded pid. A pid alone isn't enough,
// since the OS may have reused it.
func Running(rs *local.RunState) bool {
	if rs == nil {
		return false
	}
	res, err := healthClient.Get(rs.URL(ServerService) + HealthPath)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var h local.Health
	return res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&h) == nil && h.PID == rs.PID
}

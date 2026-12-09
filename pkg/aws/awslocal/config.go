// Package awslocal holds what aws-local's services share: the config, the
// home and state directories, account databases and the run state.
package awslocal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"

	"github.com/6cclab/stackyard/pkg/local"
)

// Defaults. 4566 is the port LocalStack used, so configs written for it
// (AWS_ENDPOINT_URL, Terraform endpoints) work unchanged.
const (
	DefaultPort = 4566
	// DefaultDNSPort answers Route 53 queries over UDP on the edge's port
	// number, as gcp-local answers Cloud DNS on its port. 5353 is mDNS,
	// which macOS already listens on.
	DefaultDNSPort = DefaultPort
	DefaultAccount = "000000000000"
	DefaultRegion  = "us-east-1"
	// DefaultSMTPPort is where SES receives mail unless the config says otherwise.
	DefaultSMTPPort = 2525
)

// Paths every aws-local server answers.
const (
	// HealthPath is the health check `stackyard aws status` probes.
	HealthPath = "/_aws-local/health"
	// ConsolePrefix is where the console is served.
	ConsolePrefix = "/_aws-local/"
	// AssetPrefix is where the console's built files are served, as
	// gcp-local serves them too. No S3 bucket can have this name, so the
	// edge can send it to the console.
	AssetPrefix = "/_console/"
)

// Environment variables that override the config file.
const (
	EnvEC2InstanceContainers = "AWS_LOCAL_EC2_INSTANCE_CONTAINERS"
	EnvVerifySignatures      = "AWS_LOCAL_VERIFY_SIGNATURES"
	EnvIAMEnforcement        = "AWS_LOCAL_IAM_ENFORCEMENT"
	EnvHome                  = "AWS_LOCAL_HOME"
	EnvPort                  = "AWS_LOCAL_PORT"
	EnvRegion                = "AWS_LOCAL_DEFAULT_REGION"
	EnvDNSPort               = "AWS_LOCAL_DNS_PORT"
)

// Config is aws-local's configuration.
type Config struct {
	EC2 struct {
		InstanceContainers string `json:"instance_containers,omitempty"`
	} `json:"ec2,omitempty"`
	VerifySignatures bool   `json:"verify_signatures"`
	IAMEnforcement   string `json:"iam_enforcement"`
	Listen           string `json:"listen"`
	Port             int    `json:"port"`
	DNSPort          int    `json:"dns_port"`
	StateDir         string `json:"state_dir"`
	DefaultRegion    string `json:"default_region"`
	// SMTPPort is where SES receives mail. If it's taken, aws-local tries
	// the next ports. -1 turns the listener off.
	SMTPPort int `json:"smtp_port"`
	// Sandbox starts accounts in the SES and SNS sandboxes: SES sends only
	// to verified recipients, and SNS sends SMS only to verified numbers.
	Sandbox bool `json:"sandbox"`
	// Disabled lists services that answer as not emulated.
	Disabled []string `json:"disabled_services,omitempty"`
}

// Home is $AWS_LOCAL_HOME, or ~/.aws-local. It holds config.json, the run
// state and, by default, the state.
func Home() string {
	if h := os.Getenv(EnvHome); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".aws-local"
	}
	return filepath.Join(home, ".aws-local")
}

// DefaultConfigPath is config.json in Home.
func DefaultConfigPath() string { return filepath.Join(Home(), "config.json") }

// RunStatePath is where `stackyard aws start` records its pid and URL.
func RunStatePath() string { return filepath.Join(Home(), "aws-local.pid") }

// DefaultConfig is the config with no file.
func DefaultConfig() *Config {
	return &Config{Listen: "localhost", Port: DefaultPort, DNSPort: DefaultDNSPort, StateDir: Home(), DefaultRegion: DefaultRegion, IAMEnforcement: "off", SMTPPort: DefaultSMTPPort}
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
	if mode := os.Getenv(EnvEC2InstanceContainers); mode != "" {
		cfg.EC2.InstanceContainers = mode
	}
	if p := os.Getenv(EnvPort); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: want a port number", EnvPort, p)
		}
		cfg.Port = n
	}
	if p := os.Getenv(EnvDNSPort); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: want a port number", EnvDNSPort, p)
		}
		cfg.DNSPort = n
	}
	if r := os.Getenv(EnvRegion); r != "" {
		cfg.DefaultRegion = r
	}
	if mode := os.Getenv(EnvIAMEnforcement); mode != "" {
		cfg.IAMEnforcement = mode
	}
	if value := os.Getenv(EnvVerifySignatures); value != "" {
		verify, err := strconv.ParseBool(value)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: want true or false", EnvVerifySignatures, value)
		}
		cfg.VerifySignatures = verify
	}
	return cfg, cfg.Validate()
}

var regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)

// ValidRegion reports whether s looks like an AWS region name.
func ValidRegion(s string) bool { return regionPattern.MatchString(s) }

// Validate checks the values a user can set.
func (c *Config) Validate() error {
	switch c.EC2.InstanceContainers {
	case "", "on", "off":
	default:
		return fmt.Errorf("ec2.instance_containers %q: want on or off", c.EC2.InstanceContainers)
	}
	switch c.IAMEnforcement {
	case "", "off", "log", "enforce":
	default:
		return fmt.Errorf("iam_enforcement %q: want off, log or enforce", c.IAMEnforcement)
	}
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("port %d is out of range", c.Port)
	}
	if c.SMTPPort < -1 || c.SMTPPort > 65535 {
		return fmt.Errorf("smtp_port %d is out of range: use a port number, or -1 to turn the SMTP listener off", c.SMTPPort)
	}
	if c.DNSPort < 0 || c.DNSPort > 65535 {
		return fmt.Errorf("DNS port %d is out of range", c.DNSPort)
	}
	if c.StateDir == "" {
		return errors.New("state_dir is empty")
	}
	if !ValidRegion(c.DefaultRegion) {
		return fmt.Errorf("default_region %q isn't a region name, like us-east-1", c.DefaultRegion)
	}
	return nil
}

// Enabled reports whether a service is on.
func (c *Config) Enabled(service string) bool { return !slices.Contains(c.Disabled, service) }

// Addr is the host:port the edge listens on.
func (c *Config) Addr() string { return net.JoinHostPort(c.Listen, strconv.Itoa(c.Port)) }

// EndpointURL is the edge's base URL.
func (c *Config) EndpointURL() string { return "http://" + c.Addr() }

var accountPattern = regexp.MustCompile(`^\d{12}$`)

// ValidAccount reports whether s is a 12-digit account ID. Account IDs become
// directory names, so this also keeps paths inside the state directory.
func ValidAccount(s string) bool { return accountPattern.MatchString(s) }

// AccountsDir holds one state directory per account.
func AccountsDir(stateDir string) string { return filepath.Join(stateDir, "accounts") }

// AccountDir is an account's state directory.
func AccountDir(stateDir, account string) string {
	return filepath.Join(AccountsDir(stateDir), account)
}

// OpenAccountDB opens (creating if needed) an account's SQLite database.
func OpenAccountDB(stateDir, account string) (*sql.DB, error) {
	if !ValidAccount(account) {
		return nil, fmt.Errorf("%q isn't a 12-digit account ID", account)
	}
	return local.OpenDB(AccountDir(stateDir, account))
}

// GlobalDir holds state that spans accounts: the access keys STS and IAM
// issue, which say which account a request is in.
func GlobalDir(stateDir string) string { return filepath.Join(stateDir, "global") }

// ListAccounts returns the accounts that have state.
func ListAccounts(stateDir string) ([]string, error) {
	entries, err := os.ReadDir(AccountsDir(stateDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && ValidAccount(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

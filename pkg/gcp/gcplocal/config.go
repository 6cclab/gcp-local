package gcplocal

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync/atomic"
)

// ServiceNames lists every service in startup order. The gateway, on
// PortBase itself, answers APIs gcp-local doesn't emulate (see pkg/gcp/gateway).
var ServiceNames = []string{"gateway", "storage", "pubsub", "functions", "iam", "secretmanager", "run", "firestore", "compute", "tasks", "scheduler", "kms", "artifactregistry", "eventarc", "logging", "monitoring", "dns", "redis", "sql", "spanner", "bigtable", "datastore", "bigquery", "workflows", "alloydb", "vertexai", "gke", "dataproc", "database", "auth"}

// Environment variables that override the config file.
const (
	EnvHome             = "GCP_LOCAL_HOME"
	EnvPortBase         = "GCP_LOCAL_PORT_BASE"
	EnvDefaultProject   = "GCP_LOCAL_DEFAULT_PROJECT"
	EnvIAMEnforce       = "GCP_LOCAL_IAM_ENFORCE"
	EnvSQLConnectorPort = "GCP_LOCAL_SQL_CONNECTOR_PORT"
)

// ServiceUsageConfig controls project API enablement checks.
type ServiceUsageConfig struct {
	Enforce bool `json:"enforce"`
}

// IAMConfig holds the IAM settings.
type IAMConfig struct {
	// Enforce makes the services that support it check callers against the
	// IAM policies they store (see pkg/gcp/iamcheck). Off by default.
	Enforce bool `json:"enforce"`
}

// SecretManagerConfig holds the Secret Manager settings.
type SecretManagerConfig struct {
	// ProjectIDs makes Secret Manager return names with the project ID
	// (projects/my-project/secrets/s). By default it returns the project
	// number, as Google's does. Requests take either.
	ProjectIDs bool `json:"project_ids,omitempty"`
}

// OrganizationConfig is the one Google Cloud organization a gcp-local home
// has. With no ID there is none, and projects stay outside any hierarchy
// unless they name a folder that exists.
type OrganizationConfig struct {
	// ID is the numeric organization ID, as in organizations/ID.
	ID string `json:"id,omitempty"`
	// DisplayName is the organization's primary domain, such as example.com.
	DisplayName string `json:"display_name,omitempty"`
}

// CloudSQLConfig configures the Cloud SQL service and connector listener.
type CloudSQLConfig struct {
	ConnectorPort         int    `json:"connector_port"`
	ConnectorAddress      string `json:"connector_address,omitempty"`
	AllowDeletedNameReuse bool   `json:"allow_deleted_name_reuse,omitempty"`
}

// ComputeConfig holds settings for Compute Engine.
type ComputeConfig struct {
	VMContainers string `json:"vm_containers"`
}

// ServiceConfig holds per-service settings.
type ServiceConfig struct {
	Port    int    `json:"port"`
	Listen  string `json:"listen"`
	Enabled bool   `json:"enabled"`
}

// Addr returns the host:port the service listens on.
func (sc ServiceConfig) Addr() string {
	return net.JoinHostPort(sc.Listen, strconv.Itoa(sc.Port))
}

// EndpointURL returns the base URL for a service.
func (sc ServiceConfig) EndpointURL() string {
	return "http://" + sc.Addr()
}

// DataprocConfig holds Dataproc settings.
type DataprocConfig struct {
	MaxWorkers int `json:"max_workers"`
}

// FirestoreConfig configures index checks on Firestore and Datastore queries.
type FirestoreConfig struct {
	RequireIndexes *bool `json:"require_indexes,omitempty"`
}

// IndexesRequired reports whether to check queries against the Admin indexes.
func (c FirestoreConfig) IndexesRequired() bool {
	return c.RequireIndexes == nil || *c.RequireIndexes
}

// Config is the application configuration.
type BillingConfig struct {
	ExportDataset string `json:"export_dataset,omitempty"`
}

type Config struct {
	Billing        BillingConfig            `json:"billing"`
	Firestore      FirestoreConfig          `json:"firestore"`
	DefaultProject string                   `json:"default_project"`
	PortBase       int                      `json:"port_base"`
	StateDir       string                   `json:"state_dir"`
	Services       map[string]ServiceConfig `json:"services"`
	VertexAI       VertexAIConfig           `json:"vertex_ai"`
	GKE            GKEConfig                `json:"gke"`
	CloudSQL       CloudSQLConfig           `json:"cloud_sql"`
	DNS            DNSConfig                `json:"dns"`
	Compute        ComputeConfig            `json:"compute"`
	ServiceUsage   ServiceUsageConfig       `json:"service_usage"`
	IAM            IAMConfig                `json:"iam"`
	SecretManager  SecretManagerConfig      `json:"secret_manager"`
	Organization   OrganizationConfig       `json:"organization"`
	Dataproc       DataprocConfig           `json:"dataproc"`
	// Projects holds per-project settings, by project ID.
	Projects map[string]ProjectConfig `json:"projects,omitempty"`
}

type DNSConfig struct {
	ClientLocation string `json:"client_location"`
}

// GKEConfig configures the local cluster runtime.
type GKEConfig struct {
	MaxNodesPerPool int32 `json:"max_nodes_per_pool"`
}

// ProjectConfig holds one project's settings.
type ProjectConfig struct {
	// Number replaces the number gcp-local derives from the project ID, so a
	// config that hardcodes the real one (in a default service account's
	// email, say) applies unchanged.
	Number string `json:"number,omitempty"`
}

// Home returns the gcp-local home directory: $GCP_LOCAL_HOME, or ~/.gcp-local.
// It holds config.json, the pid file and, by default, the state.
func Home() string {
	if h := os.Getenv(EnvHome); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".gcp-local"
	}
	return filepath.Join(home, ".gcp-local")
}

// DefaultConfigPath returns the config file path inside Home.
func DefaultConfigPath() string {
	return filepath.Join(Home(), "config.json")
}

// DefaultConfig returns a config with sensible defaults.
func DefaultConfig() *Config {
	cfg := &Config{
		DefaultProject: "my-project",
		CloudSQL:       CloudSQLConfig{ConnectorPort: 3307},
		DNS:            DNSConfig{ClientLocation: "us-central1"},
		Compute:        ComputeConfig{VMContainers: "auto"},
		Dataproc:       DataprocConfig{MaxWorkers: 2},
		PortBase:       9000,
		StateDir:       Home(),
		VertexAI:       VertexAIConfig{Backend: "stub", OllamaURL: "http://localhost:11434"},
		GKE:            GKEConfig{MaxNodesPerPool: 3},
		Services:       make(map[string]ServiceConfig, len(ServiceNames)),
	}
	for _, name := range ServiceNames {
		cfg.Services[name] = ServiceConfig{Listen: "localhost", Enabled: true}
	}
	cfg.applyPortBase()
	return cfg
}

// fileConfig mirrors Config with pointer fields, so a field missing from the file
// can be told apart from one set to its zero value.
type fileConfig struct {
	Billing        BillingConfig                `json:"billing"`
	DefaultProject *string                      `json:"default_project"`
	PortBase       *int                         `json:"port_base"`
	StateDir       *string                      `json:"state_dir"`
	Services       map[string]fileServiceConfig `json:"services"`
	GKE            *GKEConfig                   `json:"gke"`
	ServiceUsage   *ServiceUsageConfig          `json:"service_usage"`
	IAM            *struct {
		Enforce *bool `json:"enforce"`
	} `json:"iam"`
	SecretManager *SecretManagerConfig `json:"secret_manager"`
	CloudSQL      *struct {
		ConnectorPort         *int   `json:"connector_port"`
		ConnectorAddress      string `json:"connector_address"`
		AllowDeletedNameReuse bool   `json:"allow_deleted_name_reuse"`
	} `json:"cloud_sql"`
	Organization *OrganizationConfig `json:"organization"`
	Compute      *ComputeConfig      `json:"compute"`
	Dataproc     *struct {
		MaxWorkers *int `json:"max_workers"`
	} `json:"dataproc"`
	Projects map[string]ProjectConfig `json:"projects"`
	VertexAI json.RawMessage          `json:"vertex_ai"`
}

type fileServiceConfig struct {
	Port    *int    `json:"port"`
	Listen  *string `json:"listen"`
	Enabled *bool   `json:"enabled"`
}

// LoadFile reads the config file on top of the defaults, without environment
// overrides. A missing file yields the defaults. Use it when the config will be
// saved back, so environment values don't end up in the file.
func LoadFile(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var fc fileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	if fc.DefaultProject != nil {
		cfg.DefaultProject = *fc.DefaultProject
	}
	if fc.StateDir != nil {
		cfg.StateDir = *fc.StateDir
	}
	if fc.PortBase != nil {
		cfg.PortBase = *fc.PortBase
		cfg.applyPortBase()
	}
	if fc.ServiceUsage != nil {
		cfg.ServiceUsage = *fc.ServiceUsage
	}
	if fc.IAM != nil && fc.IAM.Enforce != nil {
		cfg.IAM.Enforce = *fc.IAM.Enforce
	}
	if fc.SecretManager != nil {
		cfg.SecretManager = *fc.SecretManager
	}
	if fc.Organization != nil {
		cfg.Organization = *fc.Organization
	}
	if len(fc.VertexAI) != 0 {
		if err := json.Unmarshal(fc.VertexAI, &cfg.VertexAI); err != nil {
			return nil, fmt.Errorf("config %s: vertex_ai: %w", path, err)
		}
	}
	if fc.GKE != nil && fc.GKE.MaxNodesPerPool != 0 {
		cfg.GKE = *fc.GKE
	}
	cfg.Billing = fc.Billing
	if fc.CloudSQL != nil {
		if fc.CloudSQL.ConnectorPort != nil {
			cfg.CloudSQL.ConnectorPort = *fc.CloudSQL.ConnectorPort
		}
		cfg.CloudSQL.ConnectorAddress = fc.CloudSQL.ConnectorAddress
		cfg.CloudSQL.AllowDeletedNameReuse = fc.CloudSQL.AllowDeletedNameReuse
	}
	if fc.Compute != nil && fc.Compute.VMContainers != "" {
		cfg.Compute = *fc.Compute
	}
	if fc.Dataproc != nil && fc.Dataproc.MaxWorkers != nil {
		cfg.Dataproc.MaxWorkers = *fc.Dataproc.MaxWorkers
	}
	cfg.Projects = fc.Projects
	for name, fsc := range fc.Services {
		sc, known := cfg.Services[name]
		if !known {
			return nil, fmt.Errorf("config %s: unknown service %q", path, name)
		}
		if fsc.Port != nil {
			sc.Port = *fsc.Port
		}
		if fsc.Listen != nil {
			sc.Listen = *fsc.Listen
		}
		if fsc.Enabled != nil {
			sc.Enabled = *fsc.Enabled
		}
		cfg.Services[name] = sc
	}

	return cfg, cfg.Validate()
}

// LoadConfig reads the config file, then applies environment overrides.
// GCP_LOCAL_PORT_BASE recomputes every service port, including ports set in the file.
func LoadConfig(path string) (*Config, error) {
	cfg, err := LoadFile(path)
	if err != nil {
		return nil, err
	}

	if p := os.Getenv(EnvPortBase); p != "" {
		base, err := strconv.Atoi(p)
		if err != nil || base < 0 || base > 65536-len(ServiceNames) {
			return nil, fmt.Errorf("%s=%q: want a port number between 0 and %d", EnvPortBase, p, 65536-len(ServiceNames))
		}
		cfg.PortBase = base
		cfg.applyPortBase()
	}
	if dp := os.Getenv(EnvDefaultProject); dp != "" {
		cfg.DefaultProject = dp
	}

	if v := os.Getenv(EnvSQLConnectorPort); v != "" {
		port, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: want a port number", EnvSQLConnectorPort, v)
		}
		cfg.CloudSQL.ConnectorPort = port
	}

	if v := os.Getenv(EnvIAMEnforce); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: use 1 or 0", EnvIAMEnforce, v)
		}
		cfg.IAM.Enforce = on
	}

	return cfg, cfg.Validate()
}

// Validate checks the values a user can set.
func (c *Config) Validate() error {
	if c.CloudSQL.ConnectorPort < 0 || c.CloudSQL.ConnectorPort > 65535 {
		return errors.New("cloud_sql.connector_port must be between 0 and 65535")
	}
	if c.Compute.VMContainers != "" && c.Compute.VMContainers != "auto" && c.Compute.VMContainers != "off" {
		return fmt.Errorf("compute.vm_containers must be auto or off")
	}
	if err := ValidateProjectID(c.DefaultProject); err != nil {
		return err
	}
	if c.Dataproc.MaxWorkers < 0 {
		return errors.New("dataproc.max_workers must be nonnegative")
	}
	if c.StateDir == "" {
		return errors.New("state_dir is empty")
	}
	for _, name := range ServiceNames {
		sc := c.Services[name]
		if sc.Port < 0 || sc.Port > 65535 {
			return fmt.Errorf("service %s: port %d is out of range", name, sc.Port)
		}
	}
	if err := c.VertexAI.Validate(); err != nil {
		return err
	}
	if c.GKE.MaxNodesPerPool < 0 {
		return errors.New("gke.max_nodes_per_pool must be positive")
	}
	if o := c.Organization; o.ID != "" || o.DisplayName != "" {
		if !projectNumberPattern.MatchString(o.ID) {
			return fmt.Errorf("organization.id %q isn't an organization ID: use up to 18 digits, not starting with 0", o.ID)
		}
		if o.DisplayName == "" {
			return errors.New("organization.display_name is empty: set the organization's domain, such as example.com")
		}
	}
	owner := map[string]string{} // number → project
	for id, pc := range c.Projects {
		if err := ValidateProjectID(id); err != nil {
			return fmt.Errorf("projects: %w", err)
		}
		if pc.Number == "" {
			continue
		}
		if !projectNumberPattern.MatchString(pc.Number) {
			return fmt.Errorf("projects: %s's number %q isn't a project number: use up to 18 digits, not starting with 0", id, pc.Number)
		}
		if other, taken := owner[pc.Number]; taken {
			a, b := min(id, other), max(id, other)
			return fmt.Errorf("projects: %s and %s have the same number, %s", a, b, pc.Number)
		}
		owner[pc.Number] = id
	}
	return nil
}

var projectNumberPattern = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// projectNumbers holds the numbers set in the config, by project ID.
var projectNumbers atomic.Pointer[map[string]string]

// UseProjectNumbers makes ProjectNumber and ResolveProject use the numbers
// the config sets. stackyard gcp start calls it before serving.
func (c *Config) UseProjectNumbers() {
	m := map[string]string{}
	for id, pc := range c.Projects {
		if pc.Number != "" {
			m[id] = pc.Number
		}
	}
	projectNumbers.Store(&m)
}

// applyPortBase sets every service port from PortBase.
func (c *Config) applyPortBase() {
	for i, name := range ServiceNames {
		sc := c.Services[name]
		sc.Port = c.PortBase + i
		c.Services[name] = sc
	}
}

// StateDirForProject returns the state directory for a project.
func (c *Config) StateDirForProject(project string) string {
	return filepath.Join(c.StateDir, "projects", project)
}

// Save writes config back to disk.
func (c *Config) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// ProjectNumber returns a project's number: the one the config sets (see
// UseProjectNumbers), or a stable 12-digit number derived from the project
// ID, so every service (and Terraform's data "google_project") reports the
// same one.
func ProjectNumber(project string) string {
	if m := projectNumbers.Load(); m != nil {
		if n, ok := (*m)[project]; ok {
			return n
		}
	}
	h := fnv.New64a()
	h.Write([]byte(project))
	return strconv.FormatUint(100000000000+h.Sum64()%900000000000, 10)
}

// ResolveProject maps a project ID or number to a project ID. Every valid
// project ID exists: gcp-local creates project state on first use. A number
// resolves if the config sets it, or if a project with that number has state
// already.
func ResolveProject(stateDir, idOrNumber string) (string, bool) {
	if ValidateProjectID(idOrNumber) == nil {
		return idOrNumber, true
	}
	if m := projectNumbers.Load(); m != nil {
		for id, n := range *m {
			if n == idOrNumber {
				return id, true
			}
		}
	}
	projects, _ := ListProjects(stateDir)
	for _, p := range projects {
		if ProjectNumber(p) == idOrNumber {
			return p, true
		}
	}
	return "", false
}

// HierarchyProject is the project name the operations of folder and
// organization policies are filed under, because operation names start
// with projects/ID. No project has it: it isn't listed.
const HierarchyProject = "gcp-local-hierarchy"

var projectIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// ValidateProjectID applies GCP's project ID rules: 6 to 30 characters, lowercase
// letters, digits and hyphens, starting with a letter and not ending with a hyphen.
// Project IDs become directory names, so this also keeps paths inside the state dir.
func ValidateProjectID(id string) error {
	if !projectIDPattern.MatchString(id) {
		return fmt.Errorf("%q isn't a valid project ID: use 6 to 30 lowercase letters, digits or hyphens, starting with a letter and not ending with a hyphen", id)
	}
	return nil
}

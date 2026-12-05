package gcplocal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultsWhenFileMissing(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)
	t.Setenv(EnvPortBase, "")
	t.Setenv(EnvDefaultProject, "")

	cfg, err := LoadConfig(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProject != "my-project" || cfg.StateDir != home {
		t.Fatalf("got project %q state dir %q", cfg.DefaultProject, cfg.StateDir)
	}
	for i, name := range ServiceNames {
		if name == "dataproc" {
			i = 27
		}
		sc := cfg.Services[name]
		if name == "gke" {
			i = 26
		}
		if sc.Port != 9000+i || sc.Listen != "localhost" || !sc.Enabled {
			t.Errorf("%s: got %+v", name, sc)
		}
	}
	if got := cfg.Services["storage"].EndpointURL(); got != "http://localhost:9001" {
		t.Errorf("storage endpoint %q", got)
	}
}

func TestFileOverridesDefaults(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvPortBase, "")
	t.Setenv(EnvDefaultProject, "")
	path := writeConfig(t, `{
		"default_project": "other-project",
		"state_dir": "/tmp/somewhere",
		"port_base": 7000,
		"services": {"pubsub": {"port": 7777, "enabled": false}}
	}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProject != "other-project" || cfg.StateDir != "/tmp/somewhere" {
		t.Fatalf("got %+v", cfg)
	}
	if got := cfg.Services["storage"].Port; got != 7001 {
		t.Errorf("storage port from port_base: got %d, want 7001", got)
	}
	pubsub := cfg.Services["pubsub"]
	if pubsub.Port != 7777 || pubsub.Enabled || pubsub.Listen != "localhost" {
		t.Errorf("pubsub: got %+v", pubsub)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvPortBase, "19000")
	t.Setenv(EnvDefaultProject, "env-project")
	path := writeConfig(t, `{"default_project": "file-project", "services": {"storage": {"port": 5555}}}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProject != "env-project" {
		t.Errorf("project %q", cfg.DefaultProject)
	}
	if got := cfg.Services["storage"].Port; got != 19001 {
		t.Errorf("env port base should win over the file's storage port: got %d", got)
	}

	// LoadFile ignores the environment, so `config PROJECT` can save without baking it in.
	fileOnly, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if fileOnly.DefaultProject != "file-project" || fileOnly.Services["storage"].Port != 5555 {
		t.Errorf("LoadFile picked up env: %+v", fileOnly)
	}
}

func TestLoadErrors(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvDefaultProject, "")
	tests := []struct {
		name, file, portBase, want string
	}{
		{"bad json", `{`, "", "parse config"},
		{"unknown service", `{"services": {"unknown-service": {}}}`, "", "unknown service"},
		{"bad project", `{"default_project": "Bad_Project"}`, "", "isn't a valid project ID"},
		{"bad env port", `{}`, "ninety", EnvPortBase},
		{"env port too high", `{}`, "65531", EnvPortBase},
		{"bad project key", `{"projects": {"Dev": {"number": "1"}}}`, "", "isn't a valid project ID"},
		{"bad number", `{"projects": {"shop-dev": {"number": "0123"}}}`, "", "isn't a project number"},
		{"number not digits", `{"projects": {"shop-dev": {"number": "12a"}}}`, "", "isn't a project number"},
		{"same number", `{"projects": {"shop-dev": {"number": "371272199218"}, "shop-prod": {"number": "371272199218"}}}`, "", "shop-dev and shop-prod have the same number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvPortBase, tt.portBase)
			_, err := LoadConfig(writeConfig(t, tt.file))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestSaveRoundTrip(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvPortBase, "")
	t.Setenv(EnvDefaultProject, "")
	path := filepath.Join(t.TempDir(), "nested", "config.json")

	cfg := DefaultConfig()
	cfg.DefaultProject = "saved-project"
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.DefaultProject != "saved-project" {
		t.Errorf("got %q", got.DefaultProject)
	}
}

func TestValidateProjectID(t *testing.T) {
	valid := []string{"my-project", "abcdef", "a23456789012345678901234567890"}
	invalid := []string{"", "short", "1starts-with-digit", "ends-with-", "Upper-case", "has_underscore", "../escape", "a234567890123456789012345678901"}
	for _, id := range valid {
		if err := ValidateProjectID(id); err != nil {
			t.Errorf("%q: %v", id, err)
		}
	}
	for _, id := range invalid {
		if ValidateProjectID(id) == nil {
			t.Errorf("%q: want error", id)
		}
	}
}

func TestProjectNumberIsStable(t *testing.T) {
	a, b := ProjectNumber("my-project"), ProjectNumber("my-project")
	if a != b || len(a) != 12 || ProjectNumber("other-project") == a {
		t.Fatalf("got %s %s", a, b)
	}
}

// A config can set a project's real number; the others keep theirs.
func TestProjectNumbersFromConfig(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvPortBase, "")
	t.Setenv(EnvDefaultProject, "")
	derived := ProjectNumber("shop-dev")
	path := writeConfig(t, `{"projects": {"shop-dev": {"number": "371272199218"}, "shop-prod": {}}}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if ProjectNumber("shop-dev") != derived {
		t.Error("loading the config changed the number before UseProjectNumbers")
	}
	cfg.UseProjectNumbers()
	t.Cleanup(func() { (&Config{}).UseProjectNumbers() })

	if got := ProjectNumber("shop-dev"); got != "371272199218" {
		t.Errorf("shop-dev: %s", got)
	}
	if got := ProjectNumber("shop-prod"); got != projectNumberOf("shop-prod") {
		t.Errorf("shop-prod (no number set): %s", got)
	}
	// The number resolves before the project has any state.
	if p, ok := ResolveProject(t.TempDir(), "371272199218"); !ok || p != "shop-dev" {
		t.Errorf("resolve: %q %v", p, ok)
	}
	if _, ok := ResolveProject(t.TempDir(), derived); ok {
		t.Error("the derived number still resolves")
	}

	// Saving keeps it.
	out := filepath.Join(t.TempDir(), "config.json")
	if err := cfg.Save(out); err != nil {
		t.Fatal(err)
	}
	again, err := LoadConfig(out)
	if err != nil {
		t.Fatal(err)
	}
	if again.Projects["shop-dev"].Number != "371272199218" {
		t.Errorf("after save: %+v", again.Projects)
	}
}

// projectNumberOf is the derived number, whatever the config sets.
func projectNumberOf(project string) string {
	saved := projectNumbers.Swap(nil)
	defer projectNumbers.Store(saved)
	return ProjectNumber(project)
}

func TestVertexAIConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Services["vertexai"].Port != 9025 || cfg.VertexAI.Backend != "stub" {
		t.Fatalf("unexpected defaults: %+v %+v", cfg.Services["vertexai"], cfg.VertexAI)
	}
	cfg, err := LoadFile(writeConfig(t, `{"vertex_ai":{"backend":"ollama","models":{"gemini-2.5-flash":"local-model"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VertexAI.OllamaURL != "http://localhost:11434" || cfg.VertexAI.Models["gemini-2.5-flash"] != "local-model" {
		t.Fatalf("unexpected configuration: %+v", cfg.VertexAI)
	}
	if _, err = LoadFile(writeConfig(t, `{"vertex_ai":{"backend":"openai"}}`)); err == nil {
		t.Fatal("accepted openai configuration without an endpoint")
	}
}

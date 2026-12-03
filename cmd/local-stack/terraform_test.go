package main

// The IaC acceptance bar from BRIEF.md, run against each config under
// examples/terraform with every IaC tool installed (Terraform, OpenTofu): apply creates the
// resources, a second plan reports no changes, import works, destroy removes
// everything, and the user's directory is left as it was.
//
// The first run downloads the Google provider (needs the network); later runs
// reuse it from a plugin cache in the user cache dir.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"local-stack/pkg/iac"
)

func TestIaCAcceptance(t *testing.T) {
	tools := []string{"terraform", "tofu"}
	for i, tool := range tools {
		t.Run(tool, func(t *testing.T) {
			t.Parallel() // separate stacks (slots) and plugin caches
			if _, err := exec.LookPath(tool); err != nil {
				t.Skipf("%s isn't installed", tool)
			}
			iacAcceptance(t, tool, 1+i)
		})
	}
}

// example is one config under examples/terraform and what its acceptance
// run checks.
type example struct {
	dir       string
	files     []string
	resources int
	imports   []importCheck
	// leftURL lists what's left after destroy; listKey is its JSON array.
	leftURL func(base int) string
	listKey string
}

// importCheck removes addr from state and imports it again by id; shows must
// then appear in `state show`.
type importCheck struct {
	addr, id string
	shows    []string
}

var examples = []example{
	{
		dir: "storage", files: []string{"main.tf", "README.txt"}, resources: 7,
		imports: []importCheck{{"google_storage_bucket.logs", "my-project/my-project-logs", []string{"location", `"EUROPE-WEST1"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/storage/v1/b?project=my-project", base+1)
		},
		listKey: "items",
	},
	{
		dir: "pubsub", files: []string{"main.tf"}, resources: 5,
		imports: []importCheck{{"google_pubsub_subscription.fulfilment", "projects/my-project/subscriptions/orders-fulfilment",
			[]string{`"attributes.region = \"eu\""`, "max_delivery_attempts = 10", `minimum_backoff = "10s"`}}},
		leftURL: func(base int) string { return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/topics", base+2) },
		listKey: "topics",
	},
	{
		dir: "iam", files: []string{"main.tf"}, resources: 11,
		imports: []importCheck{
			{"google_service_account.app", "projects/my-project/serviceAccounts/app-runner@my-project.iam.gserviceaccount.com",
				[]string{`"App runner"`, `"Runs the web app"`}},
			{"google_secret_manager_secret.db_password", "projects/my-project/secrets/db-password",
				[]string{`"db-password"`, "auto {"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/serviceAccounts", base+4)
		},
		listKey: "accounts",
	},
}

func iacAcceptance(t *testing.T, tool string, slot int) {
	s := newStack(t, slot)
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	// Terraform's plugin cache isn't safe for concurrent use, so each tool, and
	// each concurrent copy of the suite (one per TEST_PORT_OFFSET), gets its own.
	pluginCache := filepath.Join(cache, "local-stack-tests", "plugins-"+tool+"-"+firstNonEmptyEnv("TEST_PORT_OFFSET", "0"))
	os.MkdirAll(pluginCache, 0o755)
	s.env = append(s.env, "TF_PLUGIN_CACHE_DIR="+pluginCache, "TF_IN_AUTOMATION=1")

	dirs := map[string]string{}
	for _, ex := range examples {
		dir := t.TempDir()
		for _, f := range ex.files {
			data, err := os.ReadFile(filepath.Join("..", "..", "examples", "terraform", ex.dir, f))
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dir, f), data, 0o644)
		}
		dirs[ex.dir] = dir
	}
	tfIn := func(dir string) (func(...string) (string, error), func(...string) string) {
		tf := func(args ...string) (string, error) {
			return s.runIn(dir, append([]string{tool}, append(args, "-no-color")...)...)
		}
		return tf, func(args ...string) string {
			t.Helper()
			out, err := tf(args...)
			if err != nil {
				t.Fatalf("local-stack %s %s: %v\n%s", tool, strings.Join(args, " "), err, out)
			}
			return out
		}
	}

	for _, ex := range examples {
		_, mustTF := tfIn(dirs[ex.dir])
		mustTF("init", "-input=false")
	}
	s.start()

	for _, ex := range examples {
		t.Run(ex.dir, func(t *testing.T) {
			dir := dirs[ex.dir]
			tf, mustTF := tfIn(dir)
			out := mustTF("apply", "-auto-approve", "-input=false")
			if !strings.Contains(out, fmt.Sprintf("Apply complete! Resources: %d added", ex.resources)) {
				t.Fatalf("apply:\n%s", out)
			}

			// No drift: the emulator returns what the provider wrote. Exit code 0
			// means no changes, 2 means changes (and checks the wrapper passes it through).
			out, err := tf("plan", "-detailed-exitcode", "-input=false")
			if err != nil {
				t.Fatalf("plan after apply should report no changes (%v):\n%s", err, out)
			}

			for _, im := range ex.imports {
				mustTF("state", "rm", im.addr)
				if out := mustTF("import", im.addr, im.id); !strings.Contains(out, "Import successful") {
					t.Errorf("import %s:\n%s", im.addr, out)
				}
				out = mustTF("state", "show", im.addr)
				for _, want := range im.shows {
					if !strings.Contains(out, want) {
						t.Errorf("imported %s lacks %q:\n%s", im.addr, want, out)
					}
				}
			}

			if out := mustTF("destroy", "-auto-approve", "-input=false"); !strings.Contains(out, fmt.Sprintf("Destroy complete! Resources: %d destroyed", ex.resources)) {
				t.Errorf("destroy:\n%s", out)
			}
			res, err := http.Get(ex.leftURL(s.base))
			if err != nil {
				t.Fatal(err)
			}
			var list map[string][]any
			json.NewDecoder(res.Body).Decode(&list)
			res.Body.Close()
			if len(list[ex.listKey]) != 0 {
				t.Errorf("left after destroy: %v", list[ex.listKey])
			}

			// The user's directory: no override left behind, no real .terraform touched.
			if _, err := os.Stat(filepath.Join(dir, iac.OverrideFile)); !os.IsNotExist(err) {
				t.Errorf("override left behind: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, ".terraform")); !os.IsNotExist(err) {
				t.Errorf(".terraform was created: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, iac.StateFile)); err != nil {
				t.Errorf("local state file missing: %v", err)
			}
		})
	}

	// Calls the override can't redirect (here, an aliased provider block with
	// its own credentials) are blocked, not sent to Google.
	dir := dirs["storage"]
	tf, _ := tfIn(dir)
	os.WriteFile(filepath.Join(dir, "aliased.tf"), []byte(`
provider "google" {
  alias        = "elsewhere"
  project      = "my-project"
  access_token = "pretend-real-token"
}
data "google_storage_bucket" "real" {
  provider = google.elsewhere
  name     = "some-real-bucket"
}
`), 0o644)
	out, err := tf("plan", "-input=false")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || !strings.Contains(out, "local-stack blocked a call to storage.googleapis.com:443") {
		t.Errorf("aliased provider should be blocked (%v):\n%s", err, out)
	}
	os.Remove(filepath.Join(dir, "aliased.tf"))

	s.stop()
}

func TestTerraformRefusesForeignOverride(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("terraform isn't installed")
	}
	s := newStack(t, 3)
	dir := t.TempDir()
	foreign := filepath.Join(dir, iac.OverrideFile)
	os.WriteFile(foreign, []byte("# mine\n"), 0o644)
	out, err := s.runIn(dir, "terraform", "init")
	if err == nil || !strings.Contains(out, "wasn't written by local-stack") {
		t.Errorf("got %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(foreign); string(data) != "# mine\n" {
		t.Errorf("foreign override changed: %q", data)
	}
}

func TestTerraformTarget(t *testing.T) {
	tests := []struct {
		args         []string
		sub, wantDir string
	}{
		{[]string{"apply", "-auto-approve"}, "apply", "."},
		{[]string{"-chdir=infra", "plan"}, "plan", "infra"},
		{[]string{"-no-color"}, "", "."},
	}
	for _, tt := range tests {
		if sub, dir := terraformTarget(tt.args); sub != tt.sub || dir != tt.wantDir {
			t.Errorf("%v: got %q %q", tt.args, sub, dir)
		}
	}
}

func firstNonEmptyEnv(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

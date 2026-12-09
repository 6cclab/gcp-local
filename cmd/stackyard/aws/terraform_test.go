package aws

// The IaC acceptance bar from BRIEF.md, for aws-local: each config under
// examples/aws/terraform, with every IaC tool installed (Terraform,
// OpenTofu). apply creates the resources, a second plan reports no changes,
// import works, destroy removes everything, and the directory is left as it
// was. The first run downloads the AWS provider (needs the network); later
// runs reuse it from a plugin cache in the user cache dir.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	awsiac "github.com/6cclab/stackyard/pkg/aws/iac"
	"github.com/6cclab/stackyard/pkg/iac/iactest"
)

type awsExample struct {
	dir       string
	docker    bool
	env       func(*testing.T) []string
	resources int
	imports   []importCheck
	check     func(*testing.T, *instance, func(...string) string)
}

// importCheck removes addr from state and imports it again by id; shows must
// then appear in `state show`.
type importCheck struct {
	addr, id string
	shows    []string
}

var awsExamples = []awsExample{
	{
		dir: "iam", resources: 12,
		imports: []importCheck{
			{"aws_iam_role.app", "app", []string{"max_session_duration", "7200", `"platform"`}},
			{"aws_iam_policy.read_assets", "arn:aws:iam::000000000000:policy/read-assets", []string{`"Read the assets bucket"`}},
			{"aws_iam_openid_connect_provider.github", "arn:aws:iam::000000000000:oidc-provider/token.actions.githubusercontent.com", []string{`"sts.amazonaws.com"`}},
		},
	},
}

// iacTestsEnv turns on the IaC tests: real Terraform and OpenTofu providers
// against every example (TestIaCAcceptance, which takes minutes) and the
// secrets import by random ids (TestSecretsImportByRandomIDs). The Acceptance
// workflow (.github/workflows/acceptance.yml) runs it nightly and on pull
// requests that change the examples or the Terraform glue.
const iacTestsEnv = "STACKYARD_IAC_TESTS"

func TestIaCAcceptance(t *testing.T) {
	if os.Getenv(iacTestsEnv) != "1" {
		t.Skip("Set " + iacTestsEnv + "=1 to run every Terraform and OpenTofu example (about 6 minutes). CI runs them nightly.")
	}
	// Examples run side by side, each against its own instance, so a tool
	// takes about as long as its slowest examples, not their sum. Both tools
	// share one limit: each running example holds an instance, Terraform and
	// a 250 MB provider, and 32 at once was too much memory for a laptop.
	workers := make(chan struct{}, iacWorkers(t))
	for _, tool := range []string{"terraform", "tofu"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel() // separate instances and plugin caches
			if _, err := exec.LookPath(tool); err != nil {
				t.Skipf("%s isn't installed", tool)
			}
			for i, ex := range awsExamples {
				if !inShard(t, i) {
					continue
				}
				t.Run(ex.dir, func(t *testing.T) {
					t.Parallel()
					workers <- struct{}{}
					defer func() { <-workers }()
					acceptance(t, tool, ex)
				})
			}
		})
	}
}

// inShard reports whether the i-th example (0-based) belongs to this run:
// STACKYARD_IAC_SHARD=k/n runs every n-th example from the k-th (1-based),
// so CI can spread a tool's examples over n runners. Unset, it's every
// example.
func inShard(t *testing.T, i int) bool {
	v := os.Getenv("STACKYARD_IAC_SHARD")
	if v == "" {
		return true
	}
	var k, n int
	if _, err := fmt.Sscanf(v, "%d/%d", &k, &n); err != nil || n < 1 || k < 1 || k > n {
		t.Fatalf("STACKYARD_IAC_SHARD=%q: want k/n, such as 2/3", v)
	}
	return i%n == k-1
}

// iacWorkers is how many examples run at once, across both tools:
// STACKYARD_IAC_WORKERS, or defaultIACWorkers. An example spends most of its
// time in the AWS provider's own waits (an SQS queue: 25 s after create, 42 s
// after delete), not on the CPU: on an 18-core laptop all 31 at once took
// 285 s against 536 s four at a time, using under 6 cores.
func iacWorkers(t *testing.T) int {
	v := os.Getenv("STACKYARD_IAC_WORKERS")
	if v == "" {
		return defaultIACWorkers(runtime.NumCPU())
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		t.Fatalf("STACKYARD_IAC_WORKERS=%q: want a number of examples to run at once, 1 or more", v)
	}
	return n
}

// defaultIACWorkers is twice the CPUs, at most 16. Starting the AWS provider
// is the one CPU-heavy moment, and every example starts at once: nine on a
// 4-core CI runner timed out waiting for the provider to start (Acceptance
// run 47829454952). The cap of 16 is for memory.
func defaultIACWorkers(cpus int) int {
	return min(16, 2*cpus)
}

func TestDefaultIACWorkers(t *testing.T) {
	for cpus, want := range map[int]int{1: 2, 4: 8, 8: 16, 18: 16} {
		if got := defaultIACWorkers(cpus); got != want {
			t.Errorf("defaultIACWorkers(%d) = %d, want %d", cpus, got, want)
		}
	}
}

func pluginCache(t *testing.T, tool string) string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "aws-local-test", tool+"-plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// tfEnv points a test's Terraform or OpenTofu at the shared plugin cache.
//
// Every example runs the cached provider itself: init links the example's
// provider directory to the cache. With no lock file, Terraform's init
// reinstalls the provider into the cache, rewriting in place a file other
// examples are running, and their providers die mid-handshake. Allowing the
// cache to stand in for the lock file makes init reuse it untouched.
func tfEnv(t *testing.T, tool string) []string {
	return []string{"TF_PLUGIN_CACHE_DIR=" + pluginCache(t, tool), "TF_IN_AUTOMATION=1",
		"TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE=true"}
}

// lockCache holds an exclusive lock on a tool's plugin cache while init
// fills it: two inits writing the same provider at once corrupt it, and test
// runs in other processes share the cache.
func lockCache(t *testing.T, tool string) (unlock func()) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(pluginCache(t, tool), ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		t.Fatal(err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}
}

// importAll takes the resources out of state and brings them back with
// import blocks, all in one apply: the provider's import and read are the
// same as `terraform import`'s, without three commands (and their provider
// starts) for each resource. Then it checks each one's state shows what it
// should.
func importAll(t *testing.T, dir string, imports []importCheck, tf func(...string) string) {
	t.Helper()
	var outputs map[string]string
	blocks := make([]iactest.Import, len(imports))
	addrs := make([]string, len(imports))
	for i, imp := range imports {
		id := imp.id
		if name, ok := strings.CutPrefix(id, "output:"); ok {
			if outputs == nil {
				var err error
				if outputs, err = iactest.Outputs(tf("output", "-json")); err != nil {
					t.Fatal(err)
				}
			}
			id = outputs[name]
		}
		blocks[i], addrs[i] = iactest.Import{Addr: imp.addr, ID: id}, imp.addr
	}
	tf(append([]string{"state", "rm"}, addrs...)...)
	file := filepath.Join(dir, "acceptance_imports.tf")
	if err := os.WriteFile(file, []byte(iactest.ImportBlocks(blocks)), 0o644); err != nil {
		t.Fatal(err)
	}
	out := tf("apply", "-auto-approve", "-no-color", "-input=false")
	os.Remove(file)
	if want := fmt.Sprintf("%d imported, 0 added, 0 changed, 0 destroyed", len(imports)); !strings.Contains(out, want) {
		t.Errorf("import apply didn't say %q:\n%s", want, out)
	}
	shown := iactest.ResourceBlocks(tf("show", "-no-color"))
	for _, imp := range imports {
		for _, want := range imp.shows {
			if !strings.Contains(shown[imp.addr], want) {
				t.Errorf("%s after import lacks %s:\n%s", imp.addr, want, shown[imp.addr])
			}
		}
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func acceptance(t *testing.T, tool string, ex awsExample) {
	if ex.docker && os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker-backed acceptance tests")
	}
	var env []string
	if ex.env != nil {
		env = ex.env(t)
	}
	inst := startInstance(t, env...)
	inst.env = append(inst.env, tfEnv(t, tool)...)
	dir := t.TempDir()
	copyDir(t, filepath.Join("..", "..", "..", "examples", "aws", "terraform", ex.dir), dir)

	tf := func(args ...string) string {
		t.Helper()
		out, err := inst.run(t, dir, append([]string{tool}, args...)...)
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", tool, strings.Join(args, " "), err, out)
		}
		return out
	}

	func() {
		defer lockCache(t, tool)() // released even if init fails the test, or the other examples wait forever
		tf("init", "-no-color", "-input=false")
	}()
	out := tf("apply", "-auto-approve", "-no-color", "-input=false")
	if !strings.Contains(out, "Apply complete!") {
		t.Fatalf("apply:\n%s", out)
	}
	if strings.Contains(out, "Warning:") {
		t.Errorf("apply warned:\n%s", out)
	}
	state := strings.Fields(tf("state", "list"))
	managed := slices.DeleteFunc(slices.Clone(state), func(a string) bool { return strings.HasPrefix(a, "data.") })
	if len(managed) != ex.resources {
		t.Errorf("state has %d resources, want %d: %v", len(managed), ex.resources, managed)
	}

	// No drift: a second plan has nothing to do (exit code 0, not 2).
	if out, err := inst.run(t, dir, tool, "plan", "-detailed-exitcode", "-no-color", "-input=false"); err != nil {
		t.Errorf("second plan isn't empty (%v):\n%s", err, out)
	}

	if ex.check != nil {
		ex.check(t, inst, tf)
	}

	if len(ex.imports) > 0 {
		importAll(t, dir, ex.imports, tf)
		if out, err := inst.run(t, dir, tool, "plan", "-detailed-exitcode", "-no-color", "-input=false"); err != nil {
			t.Errorf("plan after import isn't empty (%v):\n%s", err, out)
		}
	}

	tf("destroy", "-auto-approve", "-no-color", "-input=false")
	if left := strings.TrimSpace(tf("state", "list")); left != "" {
		t.Errorf("state after destroy: %s", left)
	}

	// The user's directory: no override left behind, the real .terraform
	// untouched, and state in aws-local's own file.
	if _, err := os.Stat(filepath.Join(dir, awsiac.OverrideFile)); !os.IsNotExist(err) {
		t.Errorf("override left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".terraform")); !os.IsNotExist(err) {
		t.Errorf(".terraform was created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, awsiac.StateFile)); err != nil {
		t.Errorf("local state file missing: %v", err)
	}
}

// A call the override can't redirect (an aliased provider block with its
// own endpoint at real AWS) is blocked by the edge, not sent to AWS.
func TestTerraformBlocksCallsToAWS(t *testing.T) {
	const tool = "terraform"
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s isn't installed", tool)
	}
	inst := startInstance(t)
	inst.env = append(inst.env, tfEnv(t, tool)...)
	dir := t.TempDir()
	config := `
terraform {
  required_providers {
    aws = { source = "hashicorp/aws", version = "~> 6.0" }
  }
}
provider "aws" {
  region = "us-east-1"
}
provider "aws" {
  alias      = "real"
  region     = "us-east-1"
  access_key = "AKIAPRETENDREAL"
  secret_key = "pretend"
  # The provider retries a refused call 25 times, with backoff, by default.
  max_retries = 1
  endpoints {
    sts = "https://sts.amazonaws.com"
  }
}
data "aws_caller_identity" "real" {
  provider = aws.real
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	unlock := lockCache(t, tool)
	out, err := inst.run(t, dir, tool, "init", "-no-color", "-input=false")
	unlock()
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err = inst.run(t, dir, tool, "plan", "-no-color", "-input=false")
	if err == nil || !strings.Contains(out, "aws-local blocked a call to sts.amazonaws.com") {
		t.Errorf("plan with a provider aimed at AWS (%v):\n%s", err, out)
	}
}

func TestInShardSplitsEveryExampleOnce(t *testing.T) {
	for i := range 10 {
		hits := 0
		for k := 1; k <= 3; k++ {
			t.Setenv("STACKYARD_IAC_SHARD", fmt.Sprintf("%d/3", k))
			if inShard(t, i) {
				hits++
			}
		}
		if hits != 1 {
			t.Errorf("example %d is in %d of 3 shards, want 1", i, hits)
		}
	}
	t.Setenv("STACKYARD_IAC_SHARD", "")
	if !inShard(t, 7) {
		t.Error("without a shard, every example runs")
	}
}

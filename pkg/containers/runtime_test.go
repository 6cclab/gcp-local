package containers

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestContainerArgs(t *testing.T) {
	got := strings.Join(containerArgs(Container{Image: "app:1", Env: map[string]string{"B": "2", "A": "1"}, Labels: map[string]string{"k": "v"},
		Command: []string{"/bin/task", "--fast"}, Args: []string{"x"}, User: "1000:1000"}), " ")
	want := "--add-host host.docker.internal:host-gateway --add-host gcp-local.localhost:host-gateway --user 1000:1000 --label k=v -e A=1 -e B=2 --entrypoint /bin/task app:1 --fast x"
	if got != want {
		t.Errorf("args:\n%s\nwant\n%s", got, want)
	}
}

// fakeDocker writes a docker command that runs containers as the test
// says: the image name is the exit code, "block" waits until the container
// is removed, and "broken" fails as docker itself does. Run removes a
// leftover container before it starts, so "block" clears that removal first
// and only a later one (the cancel's) ends it.
func fakeDocker(t *testing.T) (*Docker, string) {
	dir := t.TempDir()
	script := `#!/bin/sh
dir="` + dir + `"
[ "$1" = run ] && echo "$@" > "$dir/run-args"
case "$1" in
rm) touch "$dir/removed-$3"; exit 0 ;;
port) [ -e "$dir/no-port" ] && { echo "Error: No public port '$3' published for $2" >&2; exit 1; }
  echo "127.0.0.1:32768"; exit 0 ;;
network) echo "$*" >> "$dir/network-args"
  case "$2" in
  ls) [ -e "$dir/no-networks" ] || printf 'net-a\nnet-b\n'; exit 0 ;;
  prune) echo "Error response from daemon: a prune operation is already running" >&2; exit 1 ;;
  esac; exit 0 ;;
logs) echo "listening"; echo "warning: slow" >&2; exit 0 ;;
ps) echo "$@" > "$dir/ps-args"
  printf 'gcp-local-fn-k1-p-eu-f\tgcp-local.function=projects/p/locations/eu/functions/f,gcp-local.kind=function,gcp-local.state=k1,other=x\n'
  printf 'gcp-local-firestore-k1\tgcp-local.kind=firestore,gcp-local.state=k1\n'; exit 0 ;;
stats) echo "$@" > "$dir/stats-args"
  printf 'gcp-local-fn-k1-p-eu-f\t72.5MiB / 3.894GiB\t12.50%%\ngcp-local-firestore-k1\t1.5GiB / 3.894GiB\n'; exit 0 ;;
run)
  [ "$2" = "-d" ] && { echo "$*" > "$dir/run-args"; echo container-id; exit 0; }
  for last; do :; done
  case "$last" in
  split) echo "to stdout"; echo "to stderr" >&2; exit 0 ;;
  block) rm -f "$dir/removed-job"; echo started > "$dir/started"; while [ ! -e "$dir/removed-job" ]; do :; done; exit 137 ;;
  broken) echo "Unable to find image" >&2; exit 125 ;;
  *) echo "output of $last"; exit "$last" ;;
  esac ;;
esac
`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Docker{Binary: bin}, dir
}

// A container's port is published on the host port the container asks for,
// or on any free one.
func TestDockerHostPort(t *testing.T) {
	d, dir := fakeDocker(t)
	for hostPort, want := range map[string]string{"": "-p 127.0.0.1::5432 ", "15432": "-p 127.0.0.1:15432:5432 "} {
		if _, err := d.Start(context.Background(), Container{Name: "db", Image: "img", Port: "5432", HostPort: hostPort}); err != nil {
			t.Fatal(err)
		}
		args, _ := os.ReadFile(filepath.Join(dir, "run-args"))
		if !strings.Contains(string(args), want) {
			t.Errorf("host port %q: docker run %s, want %q", hostPort, args, want)
		}
	}
}

// closingBuffer records what's written and whether it was closed.
type closingBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed chan struct{}
}

func newClosingBuffer() *closingBuffer { return &closingBuffer{closed: make(chan struct{})} }

func (b *closingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *closingBuffer) Close() error { close(b.closed); return nil }

func (b *closingBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *closingBuffer) wait(t *testing.T) {
	t.Helper()
	select {
	case <-b.closed:
	case <-time.After(30 * time.Second): // backstop
		t.Fatal("the output writer was never closed")
	}
}

// A container's stdout and stderr reach their own writers, which are
// closed when its output ends: followed with docker logs for a started
// container, and alongside the log for a run one.
func TestDockerOutput(t *testing.T) {
	d, _ := fakeDocker(t)
	out, errOut := newClosingBuffer(), newClosingBuffer()
	addr, err := d.Start(context.Background(), Container{Name: "web", Image: "img", Stdout: out, Stderr: errOut})
	if err != nil || addr != "127.0.0.1:32768" {
		t.Fatalf("start: %s %v", addr, err)
	}
	out.wait(t)
	errOut.wait(t)
	if out.String() != "listening\n" || errOut.String() != "warning: slow\n" {
		t.Errorf("started container's output: %q %q", out.String(), errOut.String())
	}

	out, errOut = newClosingBuffer(), newClosingBuffer()
	var log bytes.Buffer
	if code, err := d.Run(context.Background(), Container{Name: "job", Image: "img", Args: []string{"split"}, Stdout: out, Stderr: errOut}, &log); err != nil || code != 0 {
		t.Fatalf("run: %d %v", code, err)
	}
	out.wait(t)
	errOut.wait(t)
	if out.String() != "to stdout\n" || errOut.String() != "to stderr\n" || !strings.Contains(log.String(), "to stdout") || !strings.Contains(log.String(), "to stderr") {
		t.Errorf("run container's output: %q %q, log %q", out.String(), errOut.String(), log.String())
	}
}

// A container's extra ports are published too, and HostPort finds each.
func TestDockerExtraPorts(t *testing.T) {
	d, dir := fakeDocker(t)
	ctx := context.Background()
	if _, err := d.Start(ctx, Container{Name: "emu", Image: "img", Port: "9010", ExtraPorts: []string{"9020"}}); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "run-args"))
	if !strings.Contains(string(args), "-p 127.0.0.1::9010 -p 127.0.0.1::9020 ") {
		t.Errorf("docker run %s", args)
	}
	if addr, err := d.HostPort(ctx, "emu", "9020"); err != nil || addr != "127.0.0.1:32768" {
		t.Errorf("HostPort: %s %v", addr, err)
	}
}

func TestDockerRun(t *testing.T) {
	d, dir := fakeDocker(t)
	ctx := context.Background()
	for _, code := range []string{"0", "3"} {
		var log bytes.Buffer
		got, err := d.Run(ctx, Container{Name: "job", Image: "img", Args: []string{code}}, &log)
		if err != nil || strings.TrimSpace(log.String()) != "output of "+code || got != map[string]int{"0": 0, "3": 3}[code] {
			t.Errorf("exit %s: %d %v %q", code, got, err, log.String())
		}
	}
	if _, err := d.Run(ctx, Container{Name: "job", Image: "img", Args: []string{"broken"}}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "Unable to find image") {
		t.Errorf("docker failure: %v", err)
	}

	// Cancelled, the container is removed and Run returns once it's gone.
	os.Remove(filepath.Join(dir, "removed-job"))
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := d.Run(ctx, Container{Name: "job", Image: "img", Args: []string{"block"}}, &bytes.Buffer{})
		done <- err
	}()
	deadline := time.Now().Add(30 * time.Second) // backstop
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the container never started")
		}
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("cancelled run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "removed-job")); err != nil {
		t.Error("the container wasn't removed")
	}
}

// Stats lists gcp-local's containers by label, with their labels and the
// memory docker stats reports.
func TestDockerStats(t *testing.T) {
	d, dir := fakeDocker(t)
	stats, err := d.Stats(context.Background(), map[string]string{LabelState: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := os.ReadFile(filepath.Join(dir, "ps-args"))
	if !strings.Contains(string(ps), "--filter label="+LabelState+"=k1") {
		t.Errorf("docker %s", ps)
	}
	// The columns the fake prints are the ones Stats asks docker for, in
	// that order: memory, then CPU.
	args, _ := os.ReadFile(filepath.Join(dir, "stats-args"))
	if m, c := strings.Index(string(args), "{{.MemUsage}}"), strings.Index(string(args), "{{.CPUPerc}}"); m < 0 || c < m {
		t.Errorf("docker %s", args)
	}
	cpu := 12.5
	want := []Stat{
		{Name: "gcp-local-fn-k1-p-eu-f", Kind: "function", Labels: map[string]string{"gcp-local.function": "projects/p/locations/eu/functions/f", LabelKind: "function", LabelState: "k1"}, MemoryMB: 72.5, CPUPercent: &cpu},
		{Name: "gcp-local-firestore-k1", Kind: "firestore", Labels: map[string]string{LabelKind: "firestore", LabelState: "k1"}, MemoryMB: 1536},
	}
	if !reflect.DeepEqual(stats, want) {
		t.Errorf("stats:\n%+v\nwant\n%+v", stats, want)
	}
	if _, err := d.Stats(context.Background(), nil); err == nil {
		t.Error("Stats without a label would read every container")
	}
}

func TestParseMemory(t *testing.T) {
	for in, want := range map[string]float64{"612MiB": 612, "1.5GiB": 1536, "512KiB": 0.5, "1GB": 1e9 / (1 << 20), "0B": 0, "--": 0, "x MiB": 0} {
		if got := ParseMemory(in); got != want {
			t.Errorf("ParseMemory(%q) = %v, want %v", in, got, want)
		}
	}
}

// The daemon runs one network prune at a time, so RemoveNetworks lists the
// state's networks and removes them by name.
func TestRemoveNetworks(t *testing.T) {
	d, dir := fakeDocker(t)
	if err := d.RemoveNetworks(context.Background(), "k1"); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "network-args"))
	want := "network ls --format {{.Name}} --filter label=" + LabelState + "=k1\nnetwork rm net-a net-b\n"
	if string(args) != want {
		t.Errorf("docker calls:\n%s\nwant\n%s", args, want)
	}

	os.Remove(filepath.Join(dir, "network-args"))
	os.WriteFile(filepath.Join(dir, "no-networks"), nil, 0o644)
	if err := d.RemoveNetworks(context.Background(), "k1"); err != nil {
		t.Fatal(err)
	}
	if args, _ := os.ReadFile(filepath.Join(dir, "network-args")); strings.Contains(string(args), "network rm") {
		t.Errorf("removed with no networks listed: %s", args)
	}
}

// A container that exits as it starts has no published port: Start says what
// it printed, which a retained container (KeepOnExit) still has.
func TestDockerStartReportsAnExitedContainersOutput(t *testing.T) {
	d, dir := fakeDocker(t)
	os.WriteFile(filepath.Join(dir, "no-port"), nil, 0o644)
	_, err := d.Start(context.Background(), Container{Name: "db", Image: "img", Port: "8000", KeepOnExit: true})
	if err == nil || !strings.Contains(err.Error(), "No public port '8000/tcp' published for db") || !strings.Contains(err.Error(), "listening") {
		t.Fatalf("err = %v, want the port error and the container's output", err)
	}
}

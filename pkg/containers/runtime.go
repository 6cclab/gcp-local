// Package containers runs gcp-local's containers: functions built with
// buildpacks and Cloud Run services' images. Runtime is Docker (or a fake
// in tests); Pool starts a container on a service's first request and
// proxies requests to it.
package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Runtime builds images and runs containers. Docker is the real one; tests
// use a fake.
type Runtime interface {
	// Build builds dir into image with Google's buildpacks. log receives the
	// build output.
	Build(ctx context.Context, dir, image string, env map[string]string, log *bytes.Buffer) error
	// Pull makes sure image is available: a local image is used as is, any
	// other is pulled.
	Pull(ctx context.Context, image string, log *bytes.Buffer) error
	// Start runs a container and returns the host address ("127.0.0.1:port")
	// its port is reachable at.
	Start(ctx context.Context, c Container) (string, error)
	// HostPort returns the host address a running container's published
	// port is reachable at: its Port, or one of its ExtraPorts.
	HostPort(ctx context.Context, name, port string) (string, error)
	// Run runs a container until it exits, writing its output to log, and
	// returns its exit code. When ctx ends first, the container is removed
	// and Run returns ctx's error.
	Run(ctx context.Context, c Container, log io.Writer) (int, error)
	// Stop removes a container, if it exists.
	Stop(ctx context.Context, name string) error
	// RemoveImage deletes an image, if it exists.
	RemoveImage(ctx context.Context, image string) error
	// StopAll removes every container that has all the labels.
	StopAll(ctx context.Context, labels map[string]string) error
	// RemoveImages deletes every image whose name starts with prefix, and
	// returns how many it deleted.
	RemoveImages(ctx context.Context, prefix string) (int, error)
}

// Container is a container to start.
type Container struct {
	Image, Name string
	// Memory is a byte count and CPUs is a fractional CPU count.
	Memory int64
	CPUs   string
	// CPUQuota is the CPU time in microseconds per default 100ms period.
	CPUQuota int64
	Env      map[string]string
	Labels   map[string]string
	// Port is the container port the app listens on (PORT in its
	// environment); DefaultPort if empty.
	Port string
	// HostPort is the host port to publish Port on; empty means any free one.
	HostPort string
	// Unpublished skips publishing the primary application port.
	Unpublished bool
	// KeepOnExit leaves container logs available until Stop removes the container.
	KeepOnExit bool
	// Privileged runs the container privileged, as nested Kubernetes nodes need.
	Privileged bool
	// Network joins a user-defined Docker network when set.
	Network string
	// ExtraPorts are more container ports to publish, for a container that
	// serves more than one (HostPort finds each).
	ExtraPorts []string
	// Command and Args replace the image's entrypoint and arguments when set.
	Command, Args []string
	// Platform forces an image platform ("linux/amd64"); empty means the
	// image's own.
	Platform string
	// Mounts maps host directories to paths in the container.
	Mounts map[string]string
	// User runs the container as uid:gid; empty means the image's user.
	User string
	// Stdout and Stderr, when set, receive what the container prints. The
	// runtime closes them (if they're io.Closers) when its output ends.
	Stdout, Stderr io.Writer
}

// closeOutput closes a container's output writers.
func closeOutput(c Container) {
	for _, w := range []io.Writer{c.Stdout, c.Stderr} {
		if cl, ok := w.(io.Closer); ok {
			cl.Close()
		}
	}
}

// CloudSQLVolume is the Docker volume that holds the Cloud SQL sockets of the
// gcp-local home with this state key. Each database server makes its
// socket there under its connection name, as /cloudsql/PROJECT:REGION:INSTANCE
// (a directory for PostgreSQL, the socket itself for MySQL), and a Cloud Run
// container that mounts a Cloud SQL volume gets it at the mount's path. A
// named volume lives where the containers run, so the sockets never cross a
// file share between the host and Docker's VM.
func CloudSQLVolume(stateKey string) string { return "gcp-local-cloudsql-" + stateKey }

// Labels on every container gcp-local starts.
const (
	// LabelState is the short hash of the gcp-local home that started the
	// container (local.StateKey).
	LabelState = "gcp-local.state"
	// LabelKind is what the container runs: KindFunction or KindRun.
	LabelKind    = "gcp-local.kind"
	KindFunction = "function"
	KindRun      = "run"
)

const (
	// PackImage runs the pack CLI in a container, so building needs only Docker.
	PackImage = "buildpacksio/pack:0.40.11"
	// DefaultBuilder is Google's buildpacks builder, which builds functions
	// as Cloud Run functions does. It's published for linux/amd64 only, so on
	// arm64 machines builds and functions run under emulation.
	DefaultBuilder = "gcr.io/buildpacks/builder:latest"
	// DefaultPort is where containers listen unless they say otherwise, as on
	// Cloud Run.
	DefaultPort = "8080"
)

// Docker is the Runtime that shells out to the docker CLI.
type Docker struct {
	// Builder is the buildpacks builder image (DefaultBuilder if empty).
	Builder string
	// Binary is the docker CLI (docker if empty).
	Binary string
}

func (d *Docker) bin() string {
	if d.Binary != "" {
		return d.Binary
	}
	return "docker"
}

func (d *Docker) run(ctx context.Context, out *bytes.Buffer, args ...string) error {
	cmd := exec.CommandContext(ctx, d.bin(), args...)
	var buf bytes.Buffer
	if out == nil {
		out = &buf
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		if _, lookErr := exec.LookPath(d.bin()); lookErr != nil {
			return fmt.Errorf("gcp-local runs containers with Docker, and the docker command isn't installed")
		}
		return fmt.Errorf("docker %s: %w: %s", args[0], err, LastLines(out.String(), 5))
	}
	return nil
}

// Available reports whether the Docker daemon answers.
func (d *Docker) Available(ctx context.Context) error {
	if err := d.run(ctx, nil, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return fmt.Errorf("gcp-local runs containers with Docker, and Docker isn't running. Start it and deploy again (%v)", err)
	}
	return nil
}

func (d *Docker) Build(ctx context.Context, dir, image string, env map[string]string, log *bytes.Buffer) error {
	if err := d.Available(ctx); err != nil {
		return err
	}
	builder := d.Builder
	if builder == "" {
		builder = DefaultBuilder
	}
	args := []string{"run", "--rm",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", dir + ":/workspace", "-w", "/workspace",
		// A fixed key lets builds reuse their cache volumes.
		"-e", "PACK_VOLUME_KEY=gcp-local",
		PackImage, "build", image,
		"--builder", builder, "--trust-builder", "--pull-policy", "if-not-present",
		"--platform", "linux/amd64",
	}
	for _, k := range SortedKeys(env) {
		args = append(args, "--env", k+"="+env[k])
	}
	return d.run(ctx, log, args...)
}

func (d *Docker) Pull(ctx context.Context, image string, log *bytes.Buffer) error {
	if err := d.Available(ctx); err != nil {
		return err
	}
	if d.HasImage(ctx, image) {
		return nil // a local image, or one pulled before
	}
	return d.pull(ctx, image, log)
}

// PullPlatform fetches an image for an explicitly selected architecture.
func (d *Docker) PullPlatform(ctx context.Context, image, platform string, log *bytes.Buffer) error {
	var out bytes.Buffer
	if err := d.run(ctx, &out, "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", image); err == nil && strings.TrimSpace(out.String()) == platform {
		return nil
	}
	return d.run(ctx, log, "pull", "--platform", platform, image)
}

// HasImage reports whether Docker already has the named image.
func (d *Docker) HasImage(ctx context.Context, image string) bool {
	return d.run(ctx, nil, "image", "inspect", "--format", "{{.Id}}", image) == nil
}

// PullRegistry refreshes an image from its registry even when the tag is cached.
func (d *Docker) PullRegistry(ctx context.Context, image string, log *bytes.Buffer) error {
	if err := d.Available(ctx); err != nil {
		return err
	}
	return d.pull(ctx, image, log)
}

func (d *Docker) Start(ctx context.Context, c Container) (string, error) {
	d.Stop(ctx, c.Name) // a leftover from an earlier run
	port := c.Port
	if port == "" {
		port = DefaultPort
	}
	args := []string{"run", "-d"}
	if !c.KeepOnExit {
		args = append(args, "--rm")
	}
	args = append(args, "--name", c.Name)
	if !c.Unpublished {
		args = append(args, "-p", "127.0.0.1:"+c.HostPort+":"+port)
	}
	for _, extra := range c.ExtraPorts {
		args = append(args, "-p", "127.0.0.1::"+extra)
	}
	if err := d.run(ctx, nil, append(args, containerArgs(c)...)...); err != nil {
		return "", err
	}
	var addr string
	if !c.Unpublished {
		var err error
		addr, err = d.HostPort(ctx, c.Name, port)
		if err != nil {
			// The container most likely exited as it started. What it
			// printed says why; a container started with --rm may be gone
			// already, so only a retained one (KeepOnExit) is sure to have it.
			if logs := d.ContainerLogs(ctx, c.Name); logs != "" {
				err = fmt.Errorf("%w\nThe container's last output:\n%s", err, logs)
			}
			return "", err
		}
	}
	if c.Stdout != nil || c.Stderr != nil {
		// docker logs follows the container until it's removed, with its
		// stdout and stderr kept apart.
		logs := exec.Command(d.bin(), "logs", "--follow", c.Name)
		logs.Stdout, logs.Stderr = orDiscard(c.Stdout), orDiscard(c.Stderr)
		if logs.Start() == nil {
			go func() {
				logs.Wait()
				closeOutput(c)
			}()
		}
	}
	return addr, nil
}

// ContainerLogs reads a running or retained container's recent output.
func (d *Docker) ContainerLogs(ctx context.Context, name string) string {
	var out bytes.Buffer
	_ = d.run(ctx, &out, "logs", "--tail", "20", name)
	return strings.TrimSpace(out.String())
}

// ContainerRunning reports whether a retained or auto-removed container is still running.
func (d *Docker) ContainerRunning(ctx context.Context, name string) (bool, error) {
	var out bytes.Buffer
	err := d.run(ctx, &out, "inspect", "--type", "container", "--format", "{{.State.Running}}", name)
	if err != nil && (strings.Contains(out.String(), "No such object") || strings.Contains(out.String(), "No such container")) {
		return false, nil
	}
	return strings.TrimSpace(out.String()) == "true", err
}

// HostName is the name gcp-local gives the addresses it hands out (a
// Redis instance's host, say), so they work both on the host and in the
// containers it runs: the host resolves every *.localhost name to
// loopback, and each container maps it to the host.
const HostName = "gcp-local.localhost"

// HostPort asks Docker where a container's published port is.
func (d *Docker) HostPort(ctx context.Context, name, port string) (string, error) {
	var out bytes.Buffer
	if !strings.Contains(port, "/") {
		port += "/tcp"
	}
	if err := d.run(ctx, &out, "port", name, port); err != nil {
		return "", err
	}
	// "127.0.0.1:32768", possibly followed by an IPv6 line.
	addr := strings.TrimSpace(strings.SplitN(out.String(), "\n", 2)[0])
	if addr == "" {
		return "", fmt.Errorf("Docker didn't publish port %s for container %s", port, name)
	}
	return addr, nil
}

// containerArgs are docker run's options and arguments for c, after the
// name and ports.
func containerArgs(c Container) []string {
	// Lets the container reach gcp-local on the host (Docker Desktop and
	// OrbStack define it already; on Linux this adds it).
	var args []string
	// Docker inherits the network owner's hosts file in container mode.
	if !strings.HasPrefix(c.Network, "container:") {
		args = append(args, "--add-host", "host.docker.internal:host-gateway", "--add-host", HostName+":host-gateway")
	}
	if c.Memory > 0 {
		args = append(args, "--memory", strconv.FormatInt(c.Memory, 10))
	}
	if c.CPUs != "" {
		args = append(args, "--cpus", c.CPUs)
	}
	if c.CPUQuota > 0 {
		args = append(args, "--cpu-quota", strconv.FormatInt(c.CPUQuota, 10))
	}
	if c.Privileged {
		args = append(args, "--privileged")
	}
	if c.Network != "" {
		args = append(args, "--network", c.Network)
	}
	if c.Platform != "" {
		args = append(args, "--platform", c.Platform)
	}
	if c.User != "" {
		args = append(args, "--user", c.User)
	}
	for _, host := range SortedKeys(c.Mounts) {
		args = append(args, "-v", host+":"+c.Mounts[host])
	}
	for _, k := range SortedKeys(c.Labels) {
		args = append(args, "--label", k+"="+c.Labels[k])
	}
	for _, k := range SortedKeys(c.Env) {
		args = append(args, "-e", k+"="+c.Env[k])
	}
	if len(c.Command) > 0 {
		args = append(args, "--entrypoint", c.Command[0])
	}
	args = append(args, c.Image)
	if len(c.Command) > 1 {
		args = append(args, c.Command[1:]...)
	}
	return append(args, c.Args...)
}

// lockedWriter serializes writes.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// dockerFailed is docker run's exit code when it couldn't start the
// container at all (as opposed to the container's own exit code).
const dockerFailed = 125

func (d *Docker) Run(ctx context.Context, c Container, log io.Writer) (int, error) {
	d.Stop(ctx, c.Name) // a leftover from an earlier run
	var out bytes.Buffer
	cmd := exec.Command(d.bin(), append([]string{"run", "--rm", "--name", c.Name}, containerArgs(c)...)...)
	// exec copies stdout and stderr on separate goroutines, so what both
	// write to is locked.
	both := &lockedWriter{w: io.MultiWriter(log, &out)}
	cmd.Stdout, cmd.Stderr = io.MultiWriter(both, orDiscard(c.Stdout)), io.MultiWriter(both, orDiscard(c.Stderr))
	defer closeOutput(c)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("gcp-local runs containers with Docker, and the docker command couldn't start: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		switch {
		case err == nil:
			return 0, nil
		case errors.As(err, &exit) && exit.ExitCode() != dockerFailed:
			return exit.ExitCode(), nil
		default:
			return 0, fmt.Errorf("docker run: %w: %s", err, LastLines(out.String(), 5))
		}
	case <-ctx.Done():
		// Stopping the docker command leaves the container running; remove
		// it, then wait for the command to see it go.
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		d.Stop(stop, c.Name)
		cancel()
		<-done
		return 0, ctx.Err()
	}
}

func (d *Docker) Stop(ctx context.Context, name string) error {
	var out bytes.Buffer
	err := d.run(ctx, &out, "rm", "-f", name)
	if err != nil && strings.Contains(out.String(), "No such container") {
		return nil
	}
	return err
}

// StopGraceful lets a database flush its persistent state before removal.
func (d *Docker) StopGraceful(ctx context.Context, name string) error {
	var out bytes.Buffer
	err := d.run(ctx, &out, "stop", "--time", "15", name)
	if err != nil && strings.Contains(out.String(), "No such container") {
		return nil
	}
	return err
}

func (d *Docker) RemoveImage(ctx context.Context, image string) error {
	var out bytes.Buffer
	err := d.run(ctx, &out, "rmi", "-f", image)
	if err != nil && strings.Contains(out.String(), "No such image") {
		return nil
	}
	return err
}

func (d *Docker) StopAll(ctx context.Context, labels map[string]string) error {
	if len(labels) == 0 {
		return errors.New("StopAll needs a label: without one it would remove every container")
	}
	ids, err := d.list(ctx, labels, "{{.ID}}")
	if err != nil || len(ids) == 0 {
		return err
	}
	return d.run(ctx, nil, append([]string{"rm", "-f"}, ids...)...)
}

// Names lists the names of every container, running or not, that has all
// the labels.
func (d *Docker) Names(ctx context.Context, labels map[string]string) ([]string, error) {
	if len(labels) == 0 {
		return nil, errors.New("Names needs a label: without one it would list every container")
	}
	return d.list(ctx, labels, "{{.Names}}")
}

func (d *Docker) list(ctx context.Context, labels map[string]string, format string) ([]string, error) {
	args := []string{"ps", "-a", "--format", format}
	for _, k := range SortedKeys(labels) {
		args = append(args, "--filter", "label="+k+"="+labels[k]) // Docker matches all of them
	}
	var out bytes.Buffer
	if err := d.run(ctx, &out, args...); err != nil {
		return nil, err
	}
	return strings.Fields(out.String()), nil
}

// Stat is a running container and the memory it uses.
type Stat struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`   // its LabelKind
	Labels     map[string]string `json:"labels"` // its gcp-local.* labels
	CPUPercent *float64          `json:"-"`
	MemoryMB   float64           `json:"memoryMB"`
}

// Stats lists the running containers with all of these labels, and the
// memory each uses (one `docker stats` sample).
func (d *Docker) Stats(ctx context.Context, labels map[string]string) ([]Stat, error) {
	if len(labels) == 0 {
		return nil, errors.New("Stats needs a label: without one it would read every container")
	}
	args := []string{"ps", "--format", `{{.Names}}\t{{.Labels}}`}
	for _, k := range SortedKeys(labels) {
		args = append(args, "--filter", "label="+k+"="+labels[k])
	}
	var out bytes.Buffer
	if err := d.run(ctx, &out, args...); err != nil {
		return nil, err
	}
	var stats []Stat
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		name, list, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		labels := map[string]string{}
		for _, kv := range strings.Split(list, ",") {
			if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "gcp-local.") {
				labels[k] = v
			}
		}
		stats = append(stats, Stat{Name: name, Kind: labels[LabelKind], Labels: labels})
		names = append(names, name)
	}
	if len(names) == 0 {
		return stats, nil
	}
	out.Reset()
	if err := d.run(ctx, &out, append([]string{"stats", "--no-stream", "--format", `{{.Name}}\t{{.MemUsage}}\t{{.CPUPerc}}`}, names...)...); err != nil {
		return nil, err
	}
	mem := map[string]float64{}
	cpu := map[string]*float64{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if name, usage, ok := strings.Cut(line, "\t"); ok {
			usage, percent, _ := strings.Cut(usage, "\t")
			if raw, ok := strings.CutSuffix(strings.TrimSpace(percent), "%"); ok {
				if v, err := strconv.ParseFloat(raw, 64); err == nil {
					cpu[name] = &v
				}
			}
			used, _, _ := strings.Cut(usage, "/")
			mem[name] = ParseMemory(strings.TrimSpace(used))
		}
	}
	for i := range stats {
		stats[i].MemoryMB = mem[stats[i].Name]
		stats[i].CPUPercent = cpu[stats[i].Name]
	}
	return stats, nil
}

// ParseMemory reads a size as docker stats prints it ("612.3MiB", "1.2GiB",
// "512kB") in MiB, or 0 if it can't.
func ParseMemory(s string) float64 {
	units := []struct {
		suffix string
		mib    float64
	}{{"GiB", 1024}, {"MiB", 1}, {"KiB", 1.0 / 1024}, {"GB", 1e9 / (1 << 20)}, {"MB", 1e6 / (1 << 20)}, {"kB", 1e3 / (1 << 20)}, {"B", 1.0 / (1 << 20)}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0
			}
			return v * u.mib
		}
	}
	return 0
}

// RemoveVolume deletes a named volume, if it exists.
func (d *Docker) RemoveVolume(ctx context.Context, name string) error {
	return d.run(ctx, nil, "volume", "rm", "-f", name)
}

func (d *Docker) RemoveImages(ctx context.Context, prefix string) (int, error) {
	var out bytes.Buffer
	repo, _, _ := strings.Cut(prefix, "/")
	if err := d.run(ctx, &out, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference="+repo+"/*/*/*/*"); err != nil {
		return 0, err
	}
	var images []string
	for _, image := range strings.Fields(out.String()) {
		if strings.HasPrefix(image, prefix) {
			images = append(images, image)
		}
	}
	if len(images) == 0 {
		return 0, nil
	}
	return len(images), d.run(ctx, nil, append([]string{"rmi", "-f"}, images...)...)
}

// SortedKeys returns a map's keys in order.
func SortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// LastLines returns the last n lines of s.
func LastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// WriteLog saves a log next to a service's state.
func WriteLog(path string, log *bytes.Buffer) {
	os.WriteFile(path, log.Bytes(), 0o644)
}

// BuildDockerfile builds an image from a Dockerfile in dir.
func (d *Docker) BuildDockerfile(ctx context.Context, dir, image string, log *bytes.Buffer) error {
	return d.run(ctx, log, "build", "-t", image, dir)
}

// Push publishes an image and returns the digest of its manifest.
func (d *Docker) Push(ctx context.Context, image string, log *bytes.Buffer) (string, error) {
	var out bytes.Buffer
	err := d.run(ctx, &out, "push", image)
	out.WriteTo(log)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(log.String(), "\n") {
		_, digest, ok := strings.Cut(line, "digest: ")
		if fields := strings.Fields(digest); ok && len(fields) > 0 && strings.HasPrefix(fields[0], "sha256:") {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("Docker did not report a digest for %s", image)
}

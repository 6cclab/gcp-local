package functions

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// Runtime builds function images and runs them. The Docker runtime is the
// real one; tests use a fake.
type Runtime interface {
	// Build builds dir into image with Google's buildpacks. log receives the
	// build output.
	Build(ctx context.Context, dir, image string, env map[string]string, log *bytes.Buffer) error
	// Start runs image as a container named name, serving on container port
	// 8080, and returns the host address ("127.0.0.1:port") it's reachable at.
	Start(ctx context.Context, image, name string, env, labels map[string]string) (string, error)
	// Stop removes a container, if it exists.
	Stop(ctx context.Context, name string) error
	// RemoveImage deletes an image, if it exists.
	RemoveImage(ctx context.Context, image string) error
	// StopAll removes every container with the label key=value.
	StopAll(ctx context.Context, key, value string) error
	// RemoveImages deletes every image whose name starts with prefix, and
	// returns how many it deleted.
	RemoveImages(ctx context.Context, prefix string) (int, error)
}

const (
	// PackImage runs the pack CLI in a container, so building needs only Docker.
	PackImage = "buildpacksio/pack:0.40.11"
	// DefaultBuilder is Google's buildpacks builder, which builds functions
	// as Cloud Run functions does. It's published for linux/amd64 only, so on
	// arm64 machines builds and functions run under emulation.
	DefaultBuilder = "gcr.io/buildpacks/builder:latest"
	// containerPort is where the Functions Framework listens in the container.
	containerPort = "8080"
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
			return fmt.Errorf("local-stack builds and runs functions with Docker, and the docker command isn't installed")
		}
		return fmt.Errorf("docker %s: %w: %s", args[0], err, lastLines(out.String(), 5))
	}
	return nil
}

// Available reports whether the Docker daemon answers.
func (d *Docker) Available(ctx context.Context) error {
	if err := d.run(ctx, nil, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return fmt.Errorf("local-stack builds and runs functions with Docker, and Docker isn't running. Start it and deploy again (%v)", err)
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
		"-e", "PACK_VOLUME_KEY=local-stack",
		PackImage, "build", image,
		"--builder", builder, "--trust-builder", "--pull-policy", "if-not-present",
		"--platform", "linux/amd64",
	}
	for _, k := range sortedKeys(env) {
		args = append(args, "--env", k+"="+env[k])
	}
	return d.run(ctx, log, args...)
}

func (d *Docker) Start(ctx context.Context, image, name string, env, labels map[string]string) (string, error) {
	d.Stop(ctx, name) // a leftover from an earlier run
	args := []string{"run", "-d", "--rm", "--name", name, "--platform", "linux/amd64",
		"-p", "127.0.0.1::" + containerPort,
		// Lets the function reach local-stack on the host (Docker Desktop and
		// OrbStack define it already; on Linux this adds it).
		"--add-host", "host.docker.internal:host-gateway",
	}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	for _, k := range sortedKeys(env) {
		args = append(args, "-e", k+"="+env[k])
	}
	args = append(args, image)
	if err := d.run(ctx, nil, args...); err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := d.run(ctx, &out, "port", name, containerPort+"/tcp"); err != nil {
		return "", err
	}
	// "127.0.0.1:32768", possibly followed by an IPv6 line.
	addr := strings.TrimSpace(strings.SplitN(out.String(), "\n", 2)[0])
	if addr == "" {
		return "", fmt.Errorf("Docker didn't publish a port for container %s", name)
	}
	return addr, nil
}

func (d *Docker) Stop(ctx context.Context, name string) error {
	var out bytes.Buffer
	err := d.run(ctx, &out, "rm", "-f", name)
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

func (d *Docker) StopAll(ctx context.Context, key, value string) error {
	var out bytes.Buffer
	if err := d.run(ctx, &out, "ps", "-aq", "--filter", "label="+key+"="+value); err != nil {
		return err
	}
	ids := strings.Fields(out.String())
	if len(ids) == 0 {
		return nil
	}
	return d.run(ctx, nil, append([]string{"rm", "-f"}, ids...)...)
}

func (d *Docker) RemoveImages(ctx context.Context, prefix string) (int, error) {
	var out bytes.Buffer
	if err := d.run(ctx, &out, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference="+imageRepo+"/*/*/*/*"); err != nil {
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

// RemoveImages deletes the function images of a project under stateDir, or
// of every project when project is "". `local-stack reset` calls it.
func RemoveImages(ctx context.Context, rt Runtime, stateDir, project string) (int, error) {
	return rt.RemoveImages(ctx, imagePrefix(stateKeyOf(stateDir), project))
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// writeLog saves a build log next to the function's state.
func writeLog(path string, log *bytes.Buffer) {
	os.WriteFile(path, log.Bytes(), 0o644)
}

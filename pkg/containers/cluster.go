package containers

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Exec runs a command inside a running container.
func (d *Docker) Exec(ctx context.Context, name string, command ...string) ([]byte, error) {
	var out bytes.Buffer
	err := d.run(ctx, &out, append([]string{"exec", name}, command...)...)
	return out.Bytes(), err
}

// Running lists the names of running containers with the given labels.
func (d *Docker) Running(ctx context.Context, labels map[string]string) ([]string, error) {
	return d.names(ctx, []string{"ps", "--format", "{{.Names}}"}, labels)
}

func (d *Docker) names(ctx context.Context, args []string, labels map[string]string) ([]string, error) {
	for _, key := range SortedKeys(labels) {
		args = append(args, "--filter", "label="+key+"="+labels[key])
	}
	var out bytes.Buffer
	err := d.run(ctx, &out, args...)
	return strings.Fields(out.String()), err
}

// EnsureNetwork gives a cluster a private bridge with Docker name resolution.
func (d *Docker) EnsureNetwork(ctx context.Context, name string, labels map[string]string) error {
	if d.run(ctx, nil, "network", "inspect", "--format", "{{.Name}}", name) == nil {
		return nil
	}
	args := []string{"network", "create"}
	for _, key := range SortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return d.run(ctx, nil, append(args, name)...)
}

func (d *Docker) RemoveNetwork(ctx context.Context, name string) error {
	var out bytes.Buffer
	err := d.run(ctx, &out, "network", "rm", name)
	if err != nil && strings.Contains(out.String(), "not found") {
		return nil
	}
	return err
}

func (d *Docker) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	args := []string{"volume", "create"}
	for _, key := range SortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return d.run(ctx, nil, append(args, name)...)
}

func (d *Docker) Volumes(ctx context.Context, labels map[string]string) ([]string, error) {
	return d.names(ctx, []string{"volume", "ls", "--format", "{{.Name}}"}, labels)
}

func (d *Docker) Networks(ctx context.Context, labels map[string]string) ([]string, error) {
	return d.names(ctx, []string{"network", "ls", "--format", "{{.Name}}"}, labels)
}

// IsRunning reports whether the named container is running.
func (d *Docker) IsRunning(ctx context.Context, name string) (bool, error) {
	names, err := d.names(ctx, []string{"ps", "--filter", "name=^/" + name + "$", "--format", "{{.Names}}"}, nil)
	return len(names) != 0, err
}

// ContainerIP returns a container's address on a private bridge.
func (d *Docker) ContainerIP(ctx context.Context, name, network string) (string, error) {
	var out bytes.Buffer
	format := `{{with index .NetworkSettings.Networks "` + network + `"}}{{.IPAddress}}{{end}}`
	err := d.run(ctx, &out, "inspect", "--format", format, name)
	return strings.TrimSpace(out.String()), err
}

// ImportK3sImage copies a Docker image into the node's containerd image store.
func (d *Docker) ImportK3sImage(ctx context.Context, node, image string) error {
	save := exec.CommandContext(ctx, d.bin(), "image", "save", image)
	stream, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	save.Stderr = &stderr
	if err := save.Start(); err != nil {
		return err
	}
	load := exec.CommandContext(ctx, d.bin(), "exec", "-i", node, "ctr", "images", "import", "-")
	load.Stdin = stream
	out, loadErr := load.CombinedOutput()
	_ = stream.Close()
	saveErr := save.Wait()
	if loadErr != nil {
		return fmt.Errorf("import image %s into %s: %w: %s", image, node, loadErr, out)
	}
	if saveErr != nil {
		return fmt.Errorf("save image %s: %w: %s", image, saveErr, stderr.Bytes())
	}
	return nil
}

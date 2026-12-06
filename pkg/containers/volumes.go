package containers

import (
	"bytes"
	"context"
	"strings"
)

// CreateVolume ensures a named Docker volume exists.
func (d *Docker) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	args := []string{"volume", "create"}
	for _, key := range SortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return d.run(ctx, nil, append(args, name)...)
}

// RemoveVolumes removes named volumes matching every label.
func (d *Docker) RemoveVolumes(ctx context.Context, labels map[string]string) error {
	if len(labels) == 0 {
		return nil
	}
	args := []string{"volume", "ls", "-q"}
	for _, key := range SortedKeys(labels) {
		args = append(args, "--filter", "label="+key+"="+labels[key])
	}
	var out bytes.Buffer
	if err := d.run(ctx, &out, args...); err != nil {
		return err
	}
	names := strings.Fields(out.String())
	if len(names) == 0 {
		return nil
	}
	return d.run(ctx, nil, append([]string{"volume", "rm", "-f"}, names...)...)
}

// CreateMemoryVolume creates a tmpfs shared by the containers of one instance.
func (d *Docker) CreateMemoryVolume(ctx context.Context, name, size string, labels map[string]string) error {
	opts := "mode=1777"
	if size != "" {
		opts += ",size=" + size
	}
	args := []string{"volume", "create", "--driver", "local", "--opt", "type=tmpfs", "--opt", "device=tmpfs", "--opt", "o=" + opts}
	for _, key := range SortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return d.run(ctx, nil, append(args, name)...)
}

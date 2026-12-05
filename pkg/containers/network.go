package containers

import (
	"bytes"
	"context"
	"strings"
)

// EnsureNetwork makes a private bridge network for containers that need to
// resolve one another by name.
func (d *Docker) EnsureNetwork(ctx context.Context, name string, labels map[string]string) error {
	if d.run(ctx, nil, "network", "inspect", name) == nil {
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

// RemoveNetworks removes networks owned by the given emulator state.
func (d *Docker) RemoveNetworks(ctx context.Context, stateKey string) error {
	return d.run(ctx, nil, "network", "prune", "--force", "--filter", "label="+LabelState+"="+stateKey)
}

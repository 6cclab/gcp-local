package containers

import "context"

// RemoveNetworks removes networks owned by the given emulator state.
func (d *Docker) RemoveNetworks(ctx context.Context, stateKey string) error {
	return d.run(ctx, nil, "network", "prune", "--force", "--filter", "label="+LabelState+"="+stateKey)
}

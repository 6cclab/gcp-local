package containers

import "context"

// RemoveNetworks removes networks owned by the given emulator state. It
// removes them by name rather than with network prune, which the Docker daemon
// runs one at a time: a second emulator or test cleaning up at the same moment
// would fail with "a prune operation is already running".
func (d *Docker) RemoveNetworks(ctx context.Context, stateKey string) error {
	names, err := d.Networks(ctx, map[string]string{LabelState: stateKey})
	if err != nil || len(names) == 0 {
		return err
	}
	return d.run(ctx, nil, append([]string{"network", "rm"}, names...)...)
}

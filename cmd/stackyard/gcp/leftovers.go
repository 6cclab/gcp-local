package gcp

import (
	"context"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

// leftovers names this state dir's containers. Asked only while gcp-local
// isn't running, they're what one that was killed left running: a stop
// (SIGTERM) removes its containers, but SIGKILL leaves them until the next
// start. Without Docker there are none.
func leftovers(ctx context.Context, stateDir string) []string {
	d := &containers.Docker{}
	if d.Available(ctx) != nil {
		return nil
	}
	names, _ := d.Names(ctx, leftoverLabels(stateDir))
	return names
}

// removeLeftovers removes them, and reports how many it removed. It keeps
// volumes and networks, which hold data the next start uses.
func removeLeftovers(ctx context.Context, stateDir string) (int, error) {
	names := leftovers(ctx, stateDir)
	if len(names) == 0 {
		return 0, nil
	}
	d := &containers.Docker{}
	if err := d.StopAll(ctx, leftoverLabels(stateDir)); err != nil {
		return 0, err
	}
	return len(names), nil
}

func leftoverLabels(stateDir string) map[string]string {
	return map[string]string{containers.LabelState: local.StateKey(stateDir)}
}

func containersNoun(n int) string {
	if n == 1 {
		return "container"
	}
	return "containers"
}

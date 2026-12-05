package containerstest

import (
	"context"
	"errors"
	"slices"
)

// ClusterRuntime adds container discovery and exec to the HTTP fake.
type ClusterRuntime struct{ *Runtime }

// NewCluster returns a fake for container-backed Kubernetes tests.
func NewCluster() *ClusterRuntime { return &ClusterRuntime{Runtime: New()} }

// Running returns the fake containers with the requested labels.
func (f *ClusterRuntime) Running(_ context.Context, labels map[string]string) ([]string, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var names []string
	for name, server := range f.servers {
		matches := true
		for key, value := range labels {
			if server.c.Labels[key] != value {
				matches = false
				break
			}
		}
		if matches {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (f *ClusterRuntime) Exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.Mu.Lock()
	server, ok := f.servers[name]
	run := f.ExecFunc
	f.Mu.Unlock()
	if !ok {
		return nil, errors.New("container is not running")
	}
	if run == nil {
		return nil, errors.New("container exec is not configured")
	}
	return run(ctx, server.c, args...)
}

func (*ClusterRuntime) EnsureNetwork(context.Context, string, map[string]string) error { return nil }
func (*ClusterRuntime) EnsureVolume(context.Context, string, map[string]string) error  { return nil }
func (*ClusterRuntime) RemoveNetwork(context.Context, string) error                    { return nil }
func (*ClusterRuntime) RemoveVolume(context.Context, string) error                     { return nil }

func (f *ClusterRuntime) StopAll(ctx context.Context, labels map[string]string) error {
	names, err := f.Running(ctx, labels)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := f.Stop(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

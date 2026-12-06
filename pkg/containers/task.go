package containers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
)

// PublishedPort is a port published on the task's network container.
type PublishedPort struct {
	ContainerPort string
	HostPort      string
}

// TaskContainer is a retained container. Retaining it lets the controller read
// its exit code and logs even when the entrypoint exits immediately.
type TaskContainer struct {
	Container
	Ports  []PublishedPort
	Health *HealthCheck
}

type HealthCheck struct {
	Command, Interval, Timeout, StartPeriod string
	Retries                                 int
}

type TaskContainerState struct {
	Running  bool
	ExitCode int
	Health   string
}

// TaskRuntime extends Runtime with lifecycle and network operations used by ECS.
type TaskRuntime interface {
	Runtime
	CreateTaskNetwork(context.Context, string, map[string]string) error
	RemoveTaskNetwork(context.Context, string) error
	StartTaskContainer(context.Context, TaskContainer) error
	InspectTaskContainer(context.Context, string) (TaskContainerState, error)
	TaskContainerLogs(context.Context, string) ([]byte, error)
	StopTaskContainer(context.Context, string) error
	RemoveVolume(context.Context, string) error
}

func (d *Docker) CreateTaskNetwork(ctx context.Context, name string, labels map[string]string) error {
	if d.run(ctx, nil, "network", "inspect", name) == nil {
		return nil
	}
	args := []string{"network", "create"}
	for _, key := range SortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return d.run(ctx, nil, append(args, name)...)
}

func (d *Docker) RemoveTaskNetwork(ctx context.Context, name string) error {
	var out bytes.Buffer
	err := d.run(ctx, &out, "network", "rm", name)
	if err != nil && strings.Contains(out.String(), "not found") {
		return nil
	}
	return err
}

func (d *Docker) StartTaskContainer(ctx context.Context, c TaskContainer) error {
	args := []string{"run", "-d", "--name", c.Name}
	for _, port := range c.Ports {
		args = append(args, "-p", "127.0.0.1:"+port.HostPort+":"+port.ContainerPort)
	}
	if health := c.Health; health != nil {
		args = append(args, "--health-cmd", health.Command, "--health-interval", health.Interval,
			"--health-timeout", health.Timeout, "--health-start-period", health.StartPeriod,
			"--health-retries", fmt.Sprint(health.Retries))
	}
	return d.run(ctx, nil, append(args, containerArgs(c.Container)...)...)
}

func (d *Docker) InspectTaskContainer(ctx context.Context, name string) (TaskContainerState, error) {
	var out bytes.Buffer
	var state struct {
		Running  bool
		ExitCode int
		Health   *struct{ Status string }
	}
	if err := d.run(ctx, &out, "inspect", "--type", "container", "--format", "{{json .State}}", name); err != nil {
		return TaskContainerState{}, err
	}
	if err := json.Unmarshal(out.Bytes(), &state); err != nil {
		return TaskContainerState{}, err
	}
	result := TaskContainerState{Running: state.Running, ExitCode: state.ExitCode}
	if state.Health != nil {
		result.Health = state.Health.Status
	}
	return result, nil
}

func (d *Docker) TaskContainerLogs(ctx context.Context, name string) ([]byte, error) {
	var out bytes.Buffer
	err := d.run(ctx, &out, "logs", name)
	return out.Bytes(), err
}

func (d *Docker) StopTaskContainer(ctx context.Context, name string) error {
	return d.run(ctx, nil, "stop", "--time", "1", name)
}

// TaskIP returns the container's IPv4 address on its task network.
func (d *Docker) TaskIP(ctx context.Context, name string) (string, error) {
	var out bytes.Buffer
	if err := d.run(ctx, &out, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name); err != nil {
		return "", err
	}
	address := strings.TrimSpace(out.String())
	if ip := net.ParseIP(address); ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("task %s has no IPv4 address", name)
	}
	return address, nil
}

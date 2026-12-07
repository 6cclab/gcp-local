package containers

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
)

// HostForContainers is the host address to listen on for a server that
// containers reach as host.docker.internal: loopback where Docker runs in a
// VM that forwards to it (Docker Desktop, OrbStack), and the default
// bridge's gateway on Linux, where loopback isn't reachable from a
// container.
func HostForContainers(ctx context.Context, docker *Docker, goos string) (string, error) {
	if docker == nil || goos != "linux" {
		return "127.0.0.1", nil
	}
	return docker.BridgeGateway(ctx)
}

// BridgeGateway returns the address of the default Docker bridge on the host.
func (d *Docker) BridgeGateway(ctx context.Context) (string, error) {
	var out bytes.Buffer
	if err := d.run(ctx, &out, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", "bridge"); err != nil {
		return "", err
	}
	address := strings.TrimSpace(out.String())
	if net.ParseIP(address) == nil {
		return "", fmt.Errorf("Docker's bridge has no gateway address")
	}
	return address, nil
}

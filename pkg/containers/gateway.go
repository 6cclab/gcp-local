package containers

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
)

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

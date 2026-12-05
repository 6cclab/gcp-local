package containers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
)

// ExecStream runs a command in a running container with separate input and output streams.
func (d *Docker) ExecStream(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, command ...string) error {
	cmd := exec.CommandContext(ctx, d.bin(), append([]string{"exec", "-i", name}, command...)...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker exec %s: %w: %s", name, err, LastLines(stderr.String(), 5))
	}
	return nil
}

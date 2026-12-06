package containers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/creack/pty"
)

// ExecStream runs a command in a running container with separate input and output streams.
func (d *Docker) ExecStream(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, command ...string) error {
	cmd := exec.CommandContext(ctx, d.bin(), append([]string{"exec", "-i", name}, command...)...)
	if stdin != nil {
		reader, writer, err := os.Pipe()
		if err != nil {
			return err
		}
		defer reader.Close()
		defer writer.Close()
		go func() {
			defer writer.Close()
			_, _ = io.Copy(writer, stdin)
		}()
		cmd.Stdin = reader
	}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker exec %s: %w: %s", name, err, LastLines(stderr.String(), 5))
	}
	return nil
}

// ExecOutput runs a command with separate stdout and stderr and preserves its
// exit error. Closing stdin tells the guest to kill the command's process group.
func (d *Docker) ExecOutput(ctx context.Context, name string, command ...string) ([]byte, []byte, error) {
	const run = `
exec 4<&0
setsid "$@" 4<&- &
pid=$!
(
	read -r unused <&4
	kill -KILL "-$pid"
) >/dev/null 2>&1 &
watcher=$!
exec 4<&-
wait "$pid"
code=$?
kill "$watcher" 2>/dev/null || :
exit "$code"
`
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()
	defer writer.Close()
	attach, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	args := append([]string{"exec", "-i", name, "/bin/sh", "-c", run, "aws-local-exec"}, command...)
	cmd := exec.CommandContext(attach, d.bin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = reader, &stdout, &stderr
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
			_ = writer.Close()
		}
		// Bound the shutdown of a lost Docker connection.
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-done:
		}
	}()
	err = cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// ExecTerminal attaches an interactive Docker exec to a pseudoterminal.
func (d *Docker) ExecTerminal(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, command ...string) error {
	cmd := exec.CommandContext(ctx, d.bin(), append([]string{"exec", "-it", name}, command...)...)
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		return err
	}
	defer terminal.Close()
	go func() { _, _ = io.Copy(terminal, stdin) }()
	_, _ = io.Copy(stdout, terminal)
	_ = terminal.Close()
	return cmd.Wait()
}

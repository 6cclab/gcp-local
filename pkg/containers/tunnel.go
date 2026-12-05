package containers

import (
	"context"
	"io"
	"net"
	"os/exec"
)

// DialTCP connects to an unpublished port through an exec session in the
// container's network namespace. It requires Bash in the target image.
func (d *Docker) DialTCP(ctx context.Context, name, port string) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	client, stream := net.Pipe()
	cmd := exec.CommandContext(ctx, d.bin(), "exec", "-i", name, "bash", "-c",
		`exec 3<>"/dev/tcp/127.0.0.1/$1" || exit; cat <&3 & reader=$!; cat >&3; kill "$reader" 2>/dev/null; wait "$reader" 2>/dev/null`, "bash", port)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		client.Close()
		stream.Close()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		stdin.Close()
		if stdout != nil {
			stdout.Close()
		}
		cancel()
		client.Close()
		stream.Close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	go func() {
		defer stdin.Close()
		_, _ = io.Copy(stdin, stream)
	}()
	go func() {
		defer stop()
		defer cancel()
		_, _ = io.Copy(stream, stdout)
		stream.Close()
		_ = cmd.Wait()
	}()
	return &tunnelConn{Conn: client, cancel: cancel}, nil
}

type tunnelConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *tunnelConn) Close() error {
	c.cancel()
	return c.Conn.Close()
}

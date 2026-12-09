package ec2

import (
	"context"
	"fmt"
	"github.com/6cclab/stackyard/pkg/local"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ResolveInstance returns the private address and lifecycle state in the caller's region.
func (s *Service) ResolveInstance(ctx context.Context, caller protocol.Caller, id string) (string, string, error) {
	instance, err := internal(s, protocol.WithCaller(ctx, caller), func(r request) (*instanceRecord, error) {
		v, err := get[instanceRecord](r, instances, id)
		return &v, err
	})
	if err != nil {
		return "", "", err
	}
	return instance.PrivateIpAddress, instance.State.Name, nil
}

// DialInstance reaches an instance's guest network namespace. Docker Desktop
// does not route container addresses from the host, so use the Docker runtime
// to open the socket in the guest. Metadata-only instances use their private IP.
func (s *Service) DialInstance(ctx context.Context, caller protocol.Caller, id, port string) (net.Conn, error) {
	host, state, err := s.ResolveInstance(ctx, caller, id)
	if err != nil {
		return nil, err
	}
	if state != "running" {
		return nil, fmt.Errorf("instance %s is %s", id, state)
	}
	if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
		return nil, fmt.Errorf("invalid instance port %q", port)
	}
	s.mu.Lock()
	guest := s.guests[id]
	s.mu.Unlock()
	if guest != nil {
		if runtime, ok := s.options.Runtime.(guestStream); ok {
			return dialGuest(ctx, runtime, guest.name, port)
		}
		if runtime, ok := s.options.Runtime.(interface {
			HostPort(context.Context, string, string) (string, error)
		}); ok {
			if address, err := runtime.HostPort(ctx, guest.name, port+"/tcp"); err == nil {
				return ec2TargetDialer.DialContext(ctx, "tcp", address)
			}
		}
	}
	return ec2TargetDialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
}

var ec2TargetDialer = local.LocalDialer(10 * time.Second)

type guestStream interface {
	ExecStream(context.Context, string, io.Reader, io.Writer, ...string) error
}

type guestConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *guestConn) Close() error {
	c.cancel()
	return c.Conn.Close()
}

func dialGuest(ctx context.Context, runtime guestStream, name, port string) (net.Conn, error) {
	// Send a readiness byte only after the guest opened the backend socket.
	const command = `
exec 3<>"/dev/tcp/127.0.0.1/$1" || exit
printf '\001'
cat <&3 &
reader=$!
exec 4<&0
cat <&4 >&3 &
writer=$!
trap 'kill "$reader" "$writer" 2>/dev/null || true' EXIT
wait "$reader"
`
	stdin, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	client, relay := net.Pipe()
	stdout, output := io.Pipe()
	ready := make(chan error, 1)
	go func() {
		defer stdin.Close()
		err := runtime.ExecStream(streamCtx, name, stdin, output, "bash", "-c", command, "aws-local-ec2", port)
		output.CloseWithError(err)
	}()
	go func() {
		defer input.Close()
		_, _ = io.Copy(input, relay)
	}()
	go func() {
		defer relay.Close()
		defer stdout.Close()
		defer cancel()
		var ack [1]byte
		_, err := io.ReadFull(stdout, ack[:])
		if err == nil && ack[0] != 1 {
			err = fmt.Errorf("unexpected guest socket response")
		}
		ready <- err
		if err == nil {
			_, _ = io.Copy(relay, stdout)
		}
	}()
	select {
	case err := <-ready:
		if err == nil {
			return &guestConn{client, cancel}, nil
		}
		cancel()
		client.Close()
		return nil, err
	case <-ctx.Done():
		cancel()
		client.Close()
		return nil, ctx.Err()
	}
}

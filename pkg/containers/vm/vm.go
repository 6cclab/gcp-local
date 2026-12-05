// Package vm runs distribution images as local VM containers.
package vm

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"

	"gcp-local/pkg/containers"
)

type Runtime interface {
	Start(context.Context, containers.Container) (string, error)
	Stop(context.Context, string) error
}

const GuestHost = "host.docker.internal"

func ListenMetadata(ctx context.Context, r Runtime, host string) (net.Listener, error) {
	if host == "" {
		host = "127.0.0.1"
		if docker, ok := r.(*containers.Docker); ok && runtime.GOOS == "linux" {
			gateway, err := docker.BridgeGateway(ctx)
			if err != nil {
				return nil, err
			}
			host = gateway
		}
	}
	return net.Listen("tcp", net.JoinHostPort(host, "0"))
}

func Start(ctx context.Context, r Runtime, c containers.Container, volume, scripts, startupMount string) error {
	if creator, ok := r.(interface {
		CreateVolume(context.Context, string, map[string]string) error
	}); ok {
		if err := creator.CreateVolume(ctx, volume, c.Labels); err != nil {
			return err
		}
	}
	if c.Mounts == nil {
		c.Mounts = make(map[string]string)
	}
	c.Mounts[volume] = "/mnt/disks/boot"
	if scripts != "" {
		c.Mounts[scripts] = startupMount
	}
	c.Unpublished = true
	c.User = "0:0"
	c.Command = []string{"/bin/sh", "-c", strings.ReplaceAll(entrypoint, "/run/local-vm/startup", strings.TrimSuffix(startupMount, ":ro"))}
	_, err := r.Start(ctx, c)
	return err
}

func Stop(ctx context.Context, r Runtime, name string) error {
	return r.Stop(ctx, name)
}

func RemoveVolume(ctx context.Context, r Runtime, name string) error {
	if remover, ok := r.(interface {
		RemoveVolume(context.Context, string) error
	}); ok {
		return remover.RemoveVolume(ctx, name)
	}
	return nil
}

const entrypoint = `
for script in /run/local-vm/startup/*; do
    if [ -x "$script" ]; then
        "$script"
        result=$?
        if [ "$result" -ne 0 ]; then
            echo "${script##*/} exited with status $result" >&2
        fi
    fi
done
exec sleep infinity
`

type Console struct {
	mu    sync.Mutex
	start int64
	data  []byte
}

const consoleLimit = 1 << 20

func (s *Console) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) >= consoleLimit {
		s.start += int64(len(s.data) + len(p) - consoleLimit)
		s.data = append(s.data[:0], p[len(p)-consoleLimit:]...)
		return len(p), nil
	}
	if trim := len(s.data) + len(p) - consoleLimit; trim > 0 {
		copy(s.data, s.data[trim:])
		s.data = s.data[:len(s.data)-trim]
		s.start += int64(trim)
	}
	s.data = append(s.data, p...)
	return len(p), nil
}

func (s *Console) Read(start int64) (string, int64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.start + int64(len(s.data))
	start = min(max(start, s.start), next)
	return strings.ToValidUTF8(string(s.data[start-s.start:]), "\uFFFD"), start, next
}

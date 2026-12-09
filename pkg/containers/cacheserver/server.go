// Package cacheserver runs cache engines through the shared container runtime.
package cacheserver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
)

type Config struct {
	Name, Image, Engine, DataDir, HostPort, Password, Network string
	Port                                                      string
	Labels                                                    map[string]string
	AppendOnly                                                bool
	StrictPort                                                bool
	Args                                                      []string
	ACLUsers                                                  []ACLUser
	Mounts                                                    map[string]string
}

type Server struct {
	Runtime                    containers.Runtime
	Client                     Client
	ReadyTimeout, PollInterval time.Duration
}

// Start replaces any container with the same name, preserving its data directory.
func (s Server) Start(ctx context.Context, cfg Config) (string, error) {
	if s.Runtime == nil {
		return "", errors.New("no container runtime is set up")
	}
	var log bytes.Buffer
	if err := s.Runtime.Pull(ctx, cfg.Image, &log); err != nil {
		return "", fmt.Errorf("the image %s couldn't be pulled: %v", cfg.Image, err)
	}
	c := containers.Container{Image: cfg.Image, Name: cfg.Name, Network: cfg.Network, Labels: cfg.Labels, HostPort: cfg.HostPort}
	if cfg.Engine == "memcached" {
		c.Port = "11211"
	} else {
		c.Port = "6379"
		appendOnly := "no"
		if cfg.AppendOnly {
			appendOnly = "yes"
		}
		c.Args = []string{"--appendonly", appendOnly, "--protected-mode", "no"}
		if cfg.Password != "" {
			c.Args = append(c.Args, "--requirepass", cfg.Password)
		}
		if cfg.DataDir != "" {
			if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
				return "", err
			}
			c.Mounts = maps.Clone(cfg.Mounts)
			if c.Mounts == nil {
				c.Mounts = map[string]string{}
			}
			c.Mounts[cfg.DataDir] = "/data"
			c.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
		}
	}
	if cfg.Port != "" {
		c.Port = cfg.Port
	}
	c.Args = append(c.Args, cfg.Args...)
	addr, err := s.Runtime.Start(ctx, c)
	if err != nil && ctx.Err() == nil && c.HostPort != "" && !cfg.StrictPort {
		c.HostPort = ""
		addr, err = s.Runtime.Start(ctx, c)
	}
	if err != nil {
		return "", fmt.Errorf("the server couldn't start: %v", err)
	}
	if err := s.waitReady(ctx, addr, cfg); err != nil {
		return "", err
	}
	for _, user := range cfg.ACLUsers {
		if err := SetACLUser(ctx, s.redisClient(), addr, cfg.Password, user); err != nil {
			return "", err
		}
	}
	return addr, nil
}

// ACLUser holds a Redis or Valkey username and the rules for ACL SETUSER.
type ACLUser struct {
	Name  string
	Rules []string
}

// SetACLUser replaces the rules for a Redis or Valkey user.
func SetACLUser(ctx context.Context, client Client, addr, password string, user ACLUser) error {
	_, err := client.Do(ctx, addr, password, append([]string{"ACL", "SETUSER", user.Name, "reset"}, user.Rules...)...)
	return err
}

func (s Server) redisClient() Client {
	if s.Client != nil {
		return s.Client
	}
	return RESP{}
}

func (s Server) waitReady(ctx context.Context, addr string, cfg Config) error {
	timeout, interval := s.ReadyTimeout, s.PollInterval
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	if interval == 0 {
		interval = 200 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if s.ping(ctx, addr, cfg) == nil {
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("the server didn't answer within %v", timeout)
			}
			return ctx.Err()
		}
	}
}

func (s Server) ping(ctx context.Context, addr string, cfg Config) error {
	if s.Client != nil || cfg.Engine != "memcached" {
		_, err := s.redisClient().Do(ctx, addr, cfg.Password, "PING")
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	if _, err := io.WriteString(conn, "version\r\n"); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "VERSION ") {
		return fmt.Errorf("unexpected Memcached reply %q", line)
	}
	return nil
}

// Remove stops the server before removing its persistent data.
func (s Server) Remove(ctx context.Context, name, dataDir string) error {
	if s.Runtime != nil {
		if err := s.Runtime.Stop(ctx, name); err != nil {
			return err
		}
	}
	if dataDir == "" {
		return nil
	}
	return os.RemoveAll(dataDir)
}

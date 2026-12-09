// Package dbserver manages database servers running in containers.
package dbserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
)

// Container configures persistent storage and the image's bootstrap environment.
func Container(engine, image, name, dir string, labels map[string]string, user, password, database string) containers.Container {
	data := filepath.Join(dir, "data")
	c := containers.Container{Image: image, Name: name, Labels: labels, Env: map[string]string{}, Mounts: map[string]string{}}
	if engine == "postgres" {
		c.Port = "5432"
		c.Env = map[string]string{"POSTGRES_USER": user, "POSTGRES_PASSWORD": password, "POSTGRES_DB": database, "PGDATA": "/var/lib/postgresql/data/pgdata"}
		c.Mounts[data] = "/var/lib/postgresql/data"
	} else {
		c.Port = "3306"
		c.Env = map[string]string{"MYSQL_ROOT_PASSWORD": password}
		c.Mounts[data] = "/var/lib/mysql"
	}
	return c
}

// Start prepares the volume and waits for the caller's login probe.
func Start[T any](ctx context.Context, rt containers.Runtime, c containers.Container, dir, setup string, timeout time.Duration, dial func(context.Context, string) (T, error)) (string, T, error) {
	var zero T
	if err := rt.Pull(ctx, c.Image, new(bytes.Buffer)); err != nil {
		return "", zero, fmt.Errorf("the image %s couldn't be pulled: %w", c.Image, err)
	}
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		return "", zero, err
	}
	entries, err := os.ReadDir(data)
	if err != nil {
		return "", zero, err
	}
	if len(entries) == 0 && setup != "" {
		initDir := filepath.Join(dir, "init")
		if err := os.MkdirAll(initDir, 0o700); err != nil {
			return "", zero, err
		}
		defer os.RemoveAll(initDir)
		if err := os.WriteFile(filepath.Join(initDir, "00-local.sql"), []byte(setup), 0o600); err != nil {
			return "", zero, err
		}
		c.Mounts[initDir] = "/docker-entrypoint-initdb.d"
	}
	addr, err := rt.Start(ctx, c)
	if err != nil && ctx.Err() == nil && c.HostPort != "" {
		c.HostPort = ""
		addr, err = rt.Start(ctx, c)
	}
	if err != nil {
		return "", zero, fmt.Errorf("the server couldn't start: %w", err)
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		conn, err := dial(readyCtx, addr)
		if err == nil {
			return addr, conn, nil
		}
		select {
		case <-readyCtx.Done():
			stopCtx, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			_ = rt.Stop(stopCtx, c.Name)
			return "", zero, fmt.Errorf("the server didn't accept logins: %w", err)
		case <-tick.C:
		}
	}
}

// CleanupError reports that a server stopped but its data could not be removed.
type CleanupError struct{ Err error }

func (e *CleanupError) Error() string { return e.Err.Error() }
func (e *CleanupError) Unwrap() error { return e.Err }

// Remove stops the container and removes its persistent data.
func Remove(ctx context.Context, rt containers.Runtime, name, dir, image string) error {
	if rt != nil {
		if err := rt.Stop(ctx, name); err != nil {
			return err
		}
	}
	err := os.RemoveAll(dir)
	if err == nil {
		return nil
	}
	if rt != nil && errors.Is(err, fs.ErrPermission) {
		// Files created by the container's UID can require a container to remove
		// them on Linux. Mount only this instance's directory for the cleanup.
		var logs bytes.Buffer
		code, cleanupErr := rt.Run(ctx, containers.Container{
			Image: image, Name: name + "-cleanup", User: "0:0", Unpublished: true,
			Mounts:  map[string]string{dir: "/dbserver-data"},
			Command: []string{"find", "/dbserver-data", "-mindepth", "1", "-delete"},
		}, &logs)
		if cleanupErr != nil {
			return &CleanupError{errors.Join(err, cleanupErr)}
		}
		if code != 0 {
			return &CleanupError{fmt.Errorf("remove database data: %s", containers.LastLines(logs.String(), 5))}
		}
		err = os.RemoveAll(dir)
		if err == nil {
			return nil
		}
	}
	return &CleanupError{err}
}

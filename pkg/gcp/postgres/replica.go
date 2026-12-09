package postgres

import (
	"bytes"
	"context"
	"fmt"

	"github.com/6cclab/stackyard/pkg/containers"
)

type NetworkRuntime interface {
	EnsureNetwork(context.Context, string, map[string]string) error
	RemoveNetwork(context.Context, string) error
}

// Seed starts with a consistent physical copy and configures streaming recovery.
func Seed(ctx context.Context, rt containers.Runtime, server containers.Container, data, dsn string) error {
	return physicalBackup(ctx, rt, server, data, dsn, "-R")
}

func BaseBackup(ctx context.Context, rt containers.Runtime, server containers.Container, data, dsn string) error {
	return physicalBackup(ctx, rt, server, data, dsn, "")
}

func physicalBackup(ctx context.Context, rt containers.Runtime, server containers.Container, data, dsn, recovery string) error {
	helper := containers.Container{
		Name: server.Name + "-seed", Image: server.Image, Labels: server.Labels,
		Network: server.Network, Unpublished: true,
		Mounts:  map[string]string{data: "/seed"},
		Env:     map[string]string{"REPLICATION_DSN": dsn},
		Command: []string{"sh", "-ec", `chown postgres:postgres /seed; exec gosu postgres pg_basebackup --dbname="$REPLICATION_DSN" -D /seed/pgdata -X stream --checkpoint=fast "$@"`, "sh"},
	}
	if recovery != "" {
		helper.Args = []string{recovery}
	}
	var logs bytes.Buffer
	code, err := rt.Run(ctx, helper, &logs)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("seed PostgreSQL replica: %s", containers.LastLines(logs.String(), 5))
	}
	return nil
}

func ReplicationArgs(retention string) []string {
	return []string{"-c", "wal_level=replica", "-c", "password_encryption=scram-sha-256", "-c", retention}
}

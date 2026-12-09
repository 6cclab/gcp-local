package alloydb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
)

func (s *Service) baseTime(n clusterName) time.Time {
	data, err := os.ReadFile(filepath.Join(s.clusterDir(n), "pitr-base-time"))
	if err != nil {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, string(data))
	return t
}

func (s *Service) configureArchive(n clusterName, c *containers.Container, enabled bool) error {
	dir := s.clusterDir(n)
	for host, container := range map[string]string{"wal": "/alloydb-wal", "recovery-wal": "/alloydb-recovery-wal"} {
		path := filepath.Join(dir, host)
		if err := os.MkdirAll(path, 0o755); err != nil {
			return err
		}
		c.Mounts[path] = container
	}
	if err := s.setArchiveEnabled(n, enabled); err != nil {
		return err
	}
	c.Env["ALLOYDB_ARCHIVE"] = "1"
	c.Args = append(c.Args, "-c", "archive_mode=on", "-c", "archive_timeout=60s",
		"-c", "archive_command=test -f /alloydb-settings/archive.disabled || test -f /alloydb-wal/%f || (cp %p /alloydb-wal/.%f && mv /alloydb-wal/.%f /alloydb-wal/%f)")
	if _, err := os.Stat(filepath.Join(dir, "recovery-pending")); err == nil {
		c.Args = append(c.Args, "-c", "hot_standby=off")
	}
	return nil
}

func (s *Service) setArchiveEnabled(n clusterName, enabled bool) error {
	file := filepath.Join(s.clusterDir(n), "settings", "archive.disabled")
	if !enabled {
		return os.WriteFile(file, nil, 0o644)
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Service) updateArchive(ctx context.Context, n clusterName, row *clusterRow) error {
	enabled := row.c.GetContinuousBackupConfig().GetEnabled()
	if err := s.setArchiveEnabled(n, enabled); err != nil {
		return err
	}
	dir := s.clusterDir(n)
	if !enabled {
		marker := filepath.Join(dir, "pitr-base-time")
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if row.c.GetClusterType() == alloydbpb.Cluster_SECONDARY {
		return nil
	}

	server := containers.Container{Name: s.containerName(n), Image: imageFor(row.c.DatabaseVersion),
		Network: s.networkName(), Labels: s.labels()}
	return s.ensureBaseBackup(ctx, n, server, row.admin)
}

func (s *Service) ensureBaseBackup(ctx context.Context, n clusterName, server containers.Container, admin string) error {
	if !s.baseTime(n).IsZero() {
		return nil
	}
	dir := s.clusterDir(n)
	base := filepath.Join(dir, "pitr-base")
	if entries, err := os.ReadDir(base); err == nil && len(entries) > 0 {
		if err := dbserver.Remove(ctx, s.opts.Runtime, server.Name+"-old-base", base, server.Image); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}
	dsn := "host=" + server.Name + " user=" + localAdmin + " password=" + dbserver.QuoteConnValue(admin) + " sslmode=disable"
	if err := postgres.BaseBackup(ctx, s.opts.Runtime, server, base, dsn); err != nil {
		return err
	}
	// Mark the completed copy atomically so an interrupted base is never used.
	pending := filepath.Join(dir, "pitr-base-time.tmp")
	if err := os.WriteFile(pending, []byte(s.opts.Now().UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		return err
	}
	return os.Rename(pending, filepath.Join(dir, "pitr-base-time"))
}

func flushArchive(ctx context.Context, pg *pgServer, dir string) error {
	conn, err := pg.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// A committed WAL record bounds the end of recovery even when the
	// database has been idle since the requested timestamp.
	if _, err := conn.ExecContext(ctx, "CREATE TEMP TABLE gcp_local_archive_barrier (n int) ON COMMIT DROP"); err != nil {
		return err
	}
	var segment string
	if err := conn.QueryRowContext(ctx, "SELECT pg_walfile_name(pg_switch_wal())").Scan(&segment); err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, segment)); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for WAL segment %s: %w", segment, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (s *Service) restoreContinuous(ctx context.Context, n clusterName, r *alloydbpb.RestoreClusterRequest) (*longrunningpb.Operation, error) {
	source := r.GetContinuousBackupSource()
	src, err := parseCluster(source.GetCluster())
	if err != nil {
		return nil, err
	}
	if !source.GetPointInTime().IsValid() || src.Project != n.Project || src == n {
		return nil, status.Error(codes.InvalidArgument, "Provide a point in time and a different source cluster in the same project.")
	}
	s.topology.Lock()
	defer s.topology.Unlock()
	s.mu.Lock()
	row, err := s.loadClusterLocked(src)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	_, exists := s.loadClusterLocked(n)
	rn := s.runs[src.String()]
	s.mu.Unlock()
	if exists == nil {
		return nil, status.Error(codes.AlreadyExists, "The destination cluster already exists.")
	}
	if status.Code(exists) != codes.NotFound {
		return nil, exists
	}
	now, target := s.opts.Now(), source.GetPointInTime().AsTime()
	config := row.c.GetContinuousBackupConfig()
	if !config.GetEnabled() || !inRecoveryWindow(now, s.baseTime(src), target, config.GetRecoveryWindowDays()) {
		return nil, status.Error(codes.FailedPrecondition, "The requested point in time is outside the source cluster's recovery window.")
	}
	in := cloneCluster(r.GetCluster())
	if in == nil {
		in = &alloydbpb.Cluster{}
	}
	if in.DatabaseVersion != 0 && in.DatabaseVersion != row.c.DatabaseVersion {
		return nil, status.Error(codes.InvalidArgument, "Restore to the source database version.")
	}
	in.DatabaseVersion = row.c.DatabaseVersion
	c, password, err := newCluster(n, in, now, randomUID())
	if err != nil {
		return nil, err
	}
	if r.GetValidateOnly() {
		return s.doneOp(n, n.String(), "restore", c)
	}
	if !rn.isReady() {
		return nil, status.Error(codes.FailedPrecondition, "The source cluster needs a ready primary instance.")
	}
	pg, ok := rn.pg.(*pgServer)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "Continuous restore requires a PostgreSQL server.")
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.StartTimeout)
	defer cancel()
	base, wal := s.clusterDir(src)+"/pitr-base", s.clusterDir(src)+"/wal"
	if err := flushArchive(ctx, pg, wal); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err := s.stageRecovery(ctx, n, c.DatabaseVersion, base, wal, target); err != nil {
		os.RemoveAll(s.clusterDir(n))
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	restored := &clusterRow{c: c, admin: row.admin, initialPassword: password}
	if err := s.saveClusterLocked(db, restored); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, n.String(), "restore", renderCluster(restored))
}

func (s *Service) stageRecovery(ctx context.Context, n clusterName, version alloydbpb.DatabaseVersion, base, wal string, target time.Time) error {
	dir := s.clusterDir(n)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var logs bytes.Buffer
	code, err := s.opts.Runtime.Run(ctx, containers.Container{
		Name: s.containerName(n) + "-recovery", Image: imageFor(version), Labels: s.labels(), Unpublished: true,
		Mounts: map[string]string{base: "/base:ro", wal: "/wal:ro", dir: "/target"},
		Env:    map[string]string{"RECOVERY_TARGET": target.UTC().Format("2006-01-02 15:04:05.999999 -07:00")},
		Command: []string{"sh", "-ec", `
mkdir -p /target/data /target/recovery-wal
cp -a /base/pgdata /target/data/
find /wal -maxdepth 1 -type f ! -name '.*' -exec cp -p {} /target/recovery-wal/ \;
d=/target/data/pgdata
rm -f "$d/standby.signal"
touch "$d/recovery.signal"
printf "restore_command = 'cp /alloydb-recovery-wal/%%f %%p'\nrecovery_target_time = '%s'\nrecovery_target_action = 'promote'\n" "$RECOVERY_TARGET" >> "$d/postgresql.auto.conf"
chown -R postgres:postgres /target/recovery-wal "$d"
`},
	}, &logs)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("stage PostgreSQL recovery: %s", containers.LastLines(logs.String(), 5))
	}
	return os.WriteFile(filepath.Join(dir, "recovery-pending"), nil, 0o600)
}

func (s *Service) clusterWithRecovery(c *alloydbpb.Cluster, n clusterName) *alloydbpb.Cluster {
	base := s.baseTime(n)
	if base.IsZero() || !c.GetContinuousBackupConfig().GetEnabled() {
		return c
	}
	out := proto.Clone(c).(*alloydbpb.Cluster)
	out.ContinuousBackupInfo = &alloydbpb.ContinuousBackupInfo{
		EnabledTime:            timestamppb.New(base),
		EarliestRestorableTime: timestamppb.New(recoveryEarliest(s.opts.Now(), base, c.GetContinuousBackupConfig().GetRecoveryWindowDays())),
	}
	return out
}

func clearRecoverySettings(ctx context.Context, pg *pgServer) error {
	for _, setting := range []string{"restore_command", "recovery_target_time", "recovery_target_action"} {
		if _, err := pg.db.ExecContext(ctx, "ALTER SYSTEM RESET "+setting); err != nil {
			return err
		}
	}
	return nil
}

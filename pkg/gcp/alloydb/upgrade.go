package alloydb

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/postgres"
)

func (s *Service) UpgradeCluster(_ context.Context, r *alloydbpb.UpgradeClusterRequest) (*longrunningpb.Operation, error) {
	n, err := parseCluster(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	_, _, err = s.checkUpgradeLocked(n, r.GetVersion())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := &alloydbpb.UpgradeClusterResponse{Status: alloydbpb.UpgradeClusterResponse_SUCCESS}
	if r.GetValidateOnly() {
		return s.doneOp(n, n.String(), "upgrade", out)
	}
	return s.dataOperation(n.String(), "upgrade", out, func(ctx context.Context, n clusterName) error {
		return s.upgrade(ctx, n, r.GetVersion())
	})
}

func (s *Service) checkUpgradeLocked(n clusterName, version alloydbpb.DatabaseVersion) (*clusterRow, *alloydbpb.Instance, error) {
	row, err := s.loadClusterLocked(n)
	if err != nil {
		return nil, nil, err
	}
	from := slices.IndexFunc(versions, func(v struct {
		Version alloydbpb.DatabaseVersion
		Image   string
	}) bool {
		return v.Version == row.c.DatabaseVersion
	})
	to := slices.IndexFunc(versions, func(v struct {
		Version alloydbpb.DatabaseVersion
		Image   string
	}) bool {
		return v.Version == version
	})
	if to <= from {
		return nil, nil, status.Error(codes.InvalidArgument, "Choose a newer supported PostgreSQL major version.")
	}
	instances, err := s.clusterInstancesLocked(n)
	if err != nil {
		return nil, nil, err
	}
	if row.c.GetClusterType() != alloydbpb.Cluster_PRIMARY || len(instances) != 1 || !s.runs[n.String()].isReady() {
		return nil, nil, status.Error(codes.FailedPrecondition, "The upgrade requires a ready primary without read pools or secondary clusters.")
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	clusters, err := s.listClustersLocked(db, "")
	if err != nil {
		return nil, nil, err
	}
	for _, other := range clusters {
		if other.c.GetSecondaryConfig().GetPrimaryClusterName() == n.String() {
			return nil, nil, status.Error(codes.FailedPrecondition, "Remove secondary clusters before upgrading.")
		}
	}
	return row, instances[0], nil
}

var upgradePaths = []string{"data", "wal", "pitr-base", "pitr-base-time", "recovery-wal"}

// recoverUpgrade keeps the original PostgreSQL volume until the new
// cluster version is durable. Open also runs this after interrupted upgrades.
func (s *Service) recoverUpgrade(n clusterName, version alloydbpb.DatabaseVersion) error {
	dir := s.clusterDir(n)
	saved := filepath.Join(dir, "before-upgrade")
	want, err := os.ReadFile(filepath.Join(saved, "target"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(want) != version.String() {
		for _, key := range upgradePaths {
			old, current := filepath.Join(saved, key), filepath.Join(dir, key)
			if _, err := os.Stat(old); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			if err := os.RemoveAll(current); err != nil {
				return err
			}
			if err := os.Rename(old, current); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(saved)
}

func (s *Service) upgrade(ctx context.Context, n clusterName, version alloydbpb.DatabaseVersion) (result error) {
	s.mu.Lock()
	old, inst, err := s.checkUpgradeLocked(n, version)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	dir := s.clusterDir(n)
	if err := s.recoverUpgrade(n, old.c.DatabaseVersion); err != nil {
		return err
	}
	dump, err := os.CreateTemp(dir, "upgrade-*.sql")
	if err != nil {
		return err
	}
	defer os.Remove(dump.Name())
	defer dump.Close()
	saved := filepath.Join(dir, "before-upgrade")
	stopped := false
	defer func() {
		if result == nil {
			return
		}
		cleanup := context.WithoutCancel(ctx)
		if stopped {
			result = errors.Join(result, s.stopServer(n), s.recoverUpgrade(n, old.c.DatabaseVersion))
			s.mu.Lock()
			if s.ctx.Err() == nil {
				rn := s.launch(n, old, inst, nil)
				s.mu.Unlock()
				<-rn.ready
				result = errors.Join(result, rn.err)
			} else {
				s.mu.Unlock()
				return
			}
		}
		result = errors.Join(result, s.setWriteFence(cleanup, n, false))
	}()
	if err := s.setWriteFence(ctx, n, true); err != nil {
		return err
	}
	if err := postgres.Exec(ctx, s.opts.Runtime, s.containerName(n), nil, dump, postgres.DumpCommand(localAdmin, "")...); err != nil {
		return err
	}
	if err := s.stopServer(n); err != nil {
		return err
	}
	stopped = true
	if err := os.MkdirAll(saved, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(saved, "target"), []byte(version.String()), 0o600); err != nil {
		return err
	}
	for _, key := range upgradePaths {
		if err := os.Rename(filepath.Join(dir, key), filepath.Join(saved, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	next := &clusterRow{c: cloneCluster(old.c), admin: old.admin, port: old.port}
	next.c.DatabaseVersion = version
	// The dump restores application roles and grants on the fresh server.
	// Startup takes a new physical base backup after restoring the dump.
	if _, err := dump.Seek(0, io.SeekStart); err != nil {
		return err
	}
	restore, err := os.OpenFile(s.restoreFile(n), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(s.restoreFile(n))
	err = postgres.FilterBootstrapRoles(dump, restore, localAdmin, quoteIdent(old.c.GetInitialUser().GetUser()), old.c.GetInitialUser().GetUser(), superRole)
	if err := errors.Join(err, restore.Close()); err != nil {
		return err
	}
	strict := filepath.Join(dir, "strict-restore")
	if err := os.WriteFile(strict, nil, 0o600); err != nil {
		return err
	}
	defer os.Remove(strict)
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return s.ctx.Err()
	}
	rn := s.launch(n, next, inst, nil)
	s.mu.Unlock()
	select {
	case <-rn.ready:
		if rn.err != nil {
			return rn.err
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return err
	}
	if current, err := s.loadClusterLocked(n); err == nil {
		next.port = current.port
	}
	next.c.UpdateTime = timestamppb.New(s.opts.Now())
	if err := s.saveClusterLocked(db, next); err != nil {
		return err
	}
	if err := s.recoverUpgrade(n, version); err != nil {
		// The upgraded database is committed. The saved data is retried on Open.
		log.Printf("alloydb: clean previous data for %s: %v", n.String(), err)
	}
	return nil
}

func (s *Service) setWriteFence(ctx context.Context, n clusterName, enabled bool) error {
	script := `
file="$PGDATA/pg_hba.conf"
if [ ! -f "$file.gcp-local-before-fence" ]; then
    cp -p "$file" "$file.gcp-local-before-fence"
    { printf '%s\n' 'host all gcp_local_admin all scram-sha-256' 'host all all all reject'; cat "$file.gcp-local-before-fence"; } > "$file.gcp-local-next"
    cat "$file.gcp-local-next" > "$file"
    rm "$file.gcp-local-next"
fi
`
	if !enabled {
		script = `file="$PGDATA/pg_hba.conf"
if [ -f "$file.gcp-local-before-fence" ]; then
    cat "$file.gcp-local-before-fence" > "$file"
    rm "$file.gcp-local-before-fence"
fi
`
	}
	script += `
gosu postgres psql -X -v ON_ERROR_STOP=1 -U gcp_local_admin -d postgres -c 'SELECT pg_reload_conf()'
`
	if enabled {
		// Keep private admin traffic available for replication, but terminate
		// existing application connections through the local socket.
		script += `gosu postgres psql -X -v ON_ERROR_STOP=1 -U gcp_local_admin -d postgres -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE backend_type = 'client backend' AND usename <> 'gcp_local_admin'"
`
	}
	return postgres.Exec(ctx, s.opts.Runtime, s.containerName(n), nil, io.Discard, "sh", "-ec", script)
}

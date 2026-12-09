package alloydb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type replicaSource struct {
	name  clusterName
	admin string
	run   *run
}

func (s *Service) networkName() string { return "gcp-local-alloydb-" + s.stateKey }

func (s *Service) checkPoolSizeLocked(n clusterName, next *alloydbpb.Instance) error {
	total := next.GetReadPoolConfig().GetNodeCount()
	if err := checkNodeCount(total); err != nil {
		return err
	}
	instances, err := s.clusterInstancesLocked(n)
	if err != nil {
		return err
	}
	for _, inst := range instances {
		if inst.Name != next.Name && inst.InstanceType == alloydbpb.Instance_READ_POOL {
			total += inst.GetReadPoolConfig().GetNodeCount()
		}
	}
	if total > maxReadPoolNodes {
		return status.Errorf(codes.InvalidArgument, "A cluster can have at most %d read pool nodes.", maxReadPoolNodes)
	}
	return nil
}

func poolNode(n clusterName, uid string, index int) clusterName {
	n.ID += ".pool-" + uid + "-" + strconv.Itoa(index)
	return n
}

func (s *Service) launchPool(n clusterName, row *clusterRow, inst *alloydbpb.Instance, done func(error)) {
	ctx, cancel := context.WithCancel(s.ctx)
	rn := &run{cancel: cancel, ready: make(chan struct{})}
	s.runs[inst.Name] = rn
	source := replicaSource{n, row.admin, s.runs[n.String()]}
	s.wg.Go(func() {
		var nodes []string
		for i := range int(inst.GetReadPoolConfig().GetNodeCount()) {
			node := poolNode(n, inst.Uid, i)
			addr, pg, err := s.up(ctx, node, row.c.DatabaseVersion, 0, row.admin, "", "", inst, &source, false)
			if err != nil {
				rn.err = err
				break
			}
			pg.Close()
			nodes = append(nodes, addr)
		}
		var listener net.Listener
		if rn.err == nil {
			addr := inst.IpAddress
			if addr == "" {
				addr = "127.0.0.1:0"
			}
			listener, rn.err = net.Listen("tcp", addr)
			if rn.err != nil && inst.IpAddress != "" {
				listener, rn.err = net.Listen("tcp", "127.0.0.1:0")
			}
			if rn.err == nil {
				rn.addr = listener.Addr().String()
			}
		}
		rn.nodes = nodes
		close(rn.ready)
		if done != nil {
			done(rn.err)
		}
		if listener == nil {
			cancel()
			return
		}
		defer cancel()
		stop := context.AfterFunc(ctx, func() { listener.Close() })
		defer stop()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			addr := rn.poolAddress()
			s.wg.Go(func() {
				defer client.Close()
				stop := context.AfterFunc(ctx, func() { client.Close() })
				defer stop()
				s.relayClient(ctx, client, addr, n, inst.Name, "")
			})
		}
	})
}

func (s *Service) stopPool(n clusterName, inst *alloydbpb.Instance, remove bool) error {
	s.mu.Lock()
	rn := s.runs[inst.Name]
	delete(s.runs, inst.Name)
	s.mu.Unlock()
	if rn != nil {
		rn.cancel()
		<-rn.ready
	}
	for i := range int(inst.GetReadPoolConfig().GetNodeCount()) {
		node := poolNode(n, inst.Uid, i)
		if s.opts.Runtime == nil {
			continue
		}
		if remove {
			if err := dbserver.Remove(context.Background(), s.opts.Runtime, s.containerName(node), s.clusterDir(node), imageFor(defaultVersion)); err != nil {
				return err
			}
			continue
		}
		if err := s.opts.Runtime.Stop(context.Background(), s.containerName(node)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) CreateSecondaryCluster(ctx context.Context, req *alloydbpb.CreateSecondaryClusterRequest) (*longrunningpb.Operation, error) {
	return s.createCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: req.GetParent(), ClusterId: req.GetClusterId(),
		Cluster: req.GetCluster(), ValidateOnly: req.GetValidateOnly()}, true)
}

func (s *Service) CreateSecondaryInstance(ctx context.Context, req *alloydbpb.CreateSecondaryInstanceRequest) (*longrunningpb.Operation, error) {
	inst := cloneInstance(req.GetInstance())
	if inst == nil {
		inst = &alloydbpb.Instance{}
	}
	inst.InstanceType = alloydbpb.Instance_SECONDARY
	return s.createInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: req.GetParent(), InstanceId: req.GetInstanceId(),
		Instance: inst, ValidateOnly: req.GetValidateOnly()}, true)
}

func (s *Service) PromoteCluster(ctx context.Context, req *alloydbpb.PromoteClusterRequest) (*longrunningpb.Operation, error) {
	return s.promote(ctx, req.GetName(), req.GetValidateOnly(), false)
}

func (s *Service) SwitchoverCluster(ctx context.Context, req *alloydbpb.SwitchoverClusterRequest) (*longrunningpb.Operation, error) {
	return s.promote(ctx, req.GetName(), req.GetValidateOnly(), true)
}

func (s *Service) promote(ctx context.Context, name string, validate, swap bool) (*longrunningpb.Operation, error) {
	n, err := parseCluster(name)
	if err != nil {
		return nil, err
	}
	s.topology.Lock()
	defer s.topology.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.StartTimeout)
	defer cancel()
	s.mu.Lock()
	row, err := s.loadClusterLocked(n)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	source, sourceErr := parseCluster(row.c.GetSecondaryConfig().GetPrimaryClusterName())
	inst, err := s.primaryLocked(n)
	if sourceErr != nil || err != nil || inst == nil || !s.runs[n.String()].isReady() {
		s.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "The cluster needs a ready secondary instance.")
	}
	old, err := s.loadClusterLocked(source)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	oldInst, err := s.primaryLocked(source)
	oldRun, newRun := s.runs[source.String()], s.runs[n.String()]
	if swap && (err != nil || oldInst == nil || !oldRun.isReady()) {
		s.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "The primary cluster needs a ready primary instance.")
	}
	s.mu.Unlock()
	verb := "promote"
	if swap {
		verb = "switchover"
	}
	if validate {
		return s.doneOp(n, name, verb, renderCluster(row))
	}
	replica, ok := newRun.pg.(*pgServer)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "Promotion requires a PostgreSQL standby.")
	}
	if swap {
		primary, ok := oldRun.pg.(*pgServer)
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "Switchover requires a PostgreSQL primary.")
		}
		if err := s.setWriteFence(ctx, source, true); err != nil {
			return nil, errors.Join(err, s.setWriteFence(context.WithoutCancel(ctx), source, false))
		}
		if err := waitForCutover(ctx, primary, replica); err != nil {
			return nil, status.Error(codes.FailedPrecondition, errors.Join(err, s.setWriteFence(context.WithoutCancel(ctx), source, false)).Error())
		}
		s.mu.Lock()
		db, err := s.db(n.Project)
		if err == nil {
			_, err = db.Exec("INSERT INTO alloydb_switchovers (source, destination) VALUES (?, ?) ON CONFLICT(source) DO NOTHING", source.String(), n.String())
		}
		s.mu.Unlock()
		if err != nil {
			return nil, errors.Join(err, s.setWriteFence(context.WithoutCancel(ctx), source, false))
		}
		if err := s.stopServer(source); err != nil {
			return nil, err
		}
		s.mu.Lock()
		err = s.commitSwitchoverLocked(db, source, n, old, row, oldInst, inst)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
	} else {
		if err := os.WriteFile(filepath.Join(s.clusterDir(n), "promote-pending"), nil, 0o600); err != nil {
			return nil, err
		}
		row.c.ClusterType, row.c.SecondaryConfig = alloydbpb.Cluster_PRIMARY, nil
		inst.InstanceType = alloydbpb.Instance_PRIMARY
		s.mu.Lock()
		db, err := s.db(n.Project)
		if err == nil {
			err = s.commitRolesLocked(db, row, inst, nil, nil)
		}
		s.mu.Unlock()
		if err != nil {
			os.Remove(filepath.Join(s.clusterDir(n), "promote-pending"))
			return nil, err
		}
	}
	if err := promotePostgres(ctx, replica); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	os.Remove(filepath.Join(s.clusterDir(n), "promote-pending"))
	if row.c.GetContinuousBackupConfig().GetEnabled() {
		server := containers.Container{Name: s.containerName(n), Image: imageFor(row.c.DatabaseVersion),
			Network: s.networkName(), Labels: s.labels()}
		if err := s.ensureBaseBackup(ctx, n, server, row.admin); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	if swap {
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return nil, s.ctx.Err()
		}
		started := s.launch(source, old, oldInst, nil)
		s.mu.Unlock()
		select {
		case <-started.ready:
			if started.err != nil {
				return nil, status.Error(codes.FailedPrecondition, started.err.Error())
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.doneOp(n, name, verb, renderCluster(row))
}

// recoverSwitchoversLocked runs before either side starts. The intent is
// recorded only after the source is fenced and the standby has caught up.
func (s *Service) recoverSwitchoversLocked(db *sql.DB) error {
	rows, err := db.Query("SELECT source, destination FROM alloydb_switchovers")
	if err != nil {
		return err
	}
	var pending [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, pair)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, pair := range pending {
		source, err := parseCluster(pair[0])
		if err != nil {
			return err
		}
		destination, err := parseCluster(pair[1])
		if err != nil {
			return err
		}
		old, err := s.loadClusterLocked(source)
		if err != nil {
			return err
		}
		next, err := s.loadClusterLocked(destination)
		if err != nil {
			return err
		}
		oldInst, err := s.primaryLocked(source)
		if err != nil || oldInst == nil {
			return fmt.Errorf("the switchover source %s has no instance: %v", source.String(), err)
		}
		nextInst, err := s.primaryLocked(destination)
		if err != nil || nextInst == nil {
			return fmt.Errorf("the switchover destination %s has no instance: %v", destination.String(), err)
		}
		if err := s.commitSwitchoverLocked(db, source, destination, old, next, oldInst, nextInst); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) commitSwitchoverLocked(db *sql.DB, source, destination clusterName, old, next *clusterRow, oldInst, nextInst *alloydbpb.Instance) error {
	data := filepath.Join(s.clusterDir(source), "data")
	previous := data + ".previous"
	if _, err := os.Stat(previous); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(data, previous); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.clusterDir(destination), "promote-pending"), nil, 0o600); err != nil {
		return err
	}
	next.c.ClusterType, next.c.SecondaryConfig = alloydbpb.Cluster_PRIMARY, nil
	nextInst.InstanceType = alloydbpb.Instance_PRIMARY
	old.c.ClusterType = alloydbpb.Cluster_SECONDARY
	old.c.SecondaryConfig = &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: destination.String()}
	oldInst.InstanceType = alloydbpb.Instance_SECONDARY
	if err := os.Remove(filepath.Join(s.clusterDir(source), "pitr-base-time")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.commitRolesLocked(db, next, nextInst, old, oldInst)
}

func (s *Service) commitRolesLocked(db *sql.DB, next *clusterRow, nextInst *alloydbpb.Instance, old *clusterRow, oldInst *alloydbpb.Instance) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.saveClusterLocked(tx, next); err != nil {
		return err
	}
	if err := s.saveInstanceLocked(tx, nextInst); err != nil {
		return err
	}
	if old != nil {
		if err := s.saveClusterLocked(tx, old); err != nil {
			return err
		}
		if err := s.saveInstanceLocked(tx, oldInst); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM alloydb_switchovers WHERE source = ?", old.c.Name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func promotePostgres(ctx context.Context, standby *pgServer) error {
	var promoted bool
	if err := standby.db.QueryRowContext(ctx, "SELECT CASE WHEN pg_is_in_recovery() THEN pg_promote(true, 30) ELSE true END").Scan(&promoted); err != nil {
		return err
	}
	if !promoted {
		return errors.New("PostgreSQL did not promote the standby.")
	}
	return nil
}

func waitForCutover(ctx context.Context, primary, standby *pgServer) error {
	if _, err := primary.db.ExecContext(ctx, "CHECKPOINT"); err != nil {
		return err
	}
	var lsn string
	if err := primary.db.QueryRowContext(ctx, "SELECT pg_current_wal_flush_lsn()::text").Scan(&lsn); err != nil {
		return err
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		var caughtUp bool
		if err := standby.db.QueryRowContext(ctx, "SELECT coalesce(pg_last_wal_replay_lsn() >= $1::pg_lsn, false)", lsn).Scan(&caughtUp); err != nil || caughtUp {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the standby to replay WAL: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (r *run) poolAddress() string {
	if len(r.nodes) == 0 {
		return ""
	}
	return r.nodes[(r.next.Add(1)-1)%uint64(len(r.nodes))]
}

// reconfigureLocked replaces a server with the new settings. It temporarily
// drops the state mutex while the container starts so reads can report maintenance.
func (s *Service) reconfigureLocked(ctx context.Context, n clusterName, row *clusterRow, old, next *alloydbpb.Instance) error {
	pool := next.InstanceType == alloydbpb.Instance_READ_POOL
	stop := func(inst *alloydbpb.Instance) error {
		s.mu.Unlock()
		defer s.mu.Lock()
		if pool {
			return s.stopPool(n, inst, false)
		}
		return s.stopServer(n)
	}
	start := func(inst *alloydbpb.Instance) *run {
		if pool {
			s.launchPool(n, row, inst, nil)
			return s.runs[inst.Name]
		}
		return s.launch(n, row, inst, nil)
	}
	if err := stop(old); err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if s.ctx.Err() != nil {
		return status.Error(codes.Unavailable, "gcp-local is stopping.")
	}
	rn := start(next)
	s.mu.Unlock()
	var err error
	select {
	case <-rn.ready:
		err = rn.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.mu.Lock()
	if err != nil {
		stop(next)
		if s.ctx.Err() == nil {
			start(old)
		}
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if pool {
		next.IpAddress = rn.addr
		for i := int(next.GetReadPoolConfig().GetNodeCount()); i < int(old.GetReadPoolConfig().GetNodeCount()); i++ {
			os.RemoveAll(s.clusterDir(poolNode(n, old.Uid, i)))
		}
	} else {
		next.IpAddress = rn.clientAddr
		if current, err := s.loadClusterLocked(n); err == nil {
			row.port = current.port
		}
	}
	return nil
}

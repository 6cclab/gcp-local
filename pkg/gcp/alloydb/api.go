package alloydb

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// regionOf parses the parent of a create call: a region, not "-".
func regionOf(parent string) (project, location string, err error) {
	project, location, err = parseLocation(parent)
	if err == nil && location == "-" {
		err = status.Errorf(codes.InvalidArgument, "Invalid parent %q: name a region, not -.", parent)
	}
	return project, location, err
}

// maskPaths returns the update mask of a request: its paths, or when it has
// none, the updatable fields the request sets.
func maskPaths(paths []string, msg proto.Message, allowed []string) []string {
	if len(paths) > 0 {
		return paths
	}
	m := msg.ProtoReflect()
	var out []string
	for _, f := range allowed {
		if fd := m.Descriptor().Fields().ByName(protoreflect.Name(f)); fd != nil && m.Has(fd) {
			out = append(out, f)
		}
	}
	return out
}

// ---- Clusters ----

func (s *Service) CreateCluster(ctx context.Context, r *alloydbpb.CreateClusterRequest) (*longrunningpb.Operation, error) {
	return s.createCluster(ctx, r, false)
}

func (s *Service) createCluster(_ context.Context, r *alloydbpb.CreateClusterRequest, secondary bool) (*longrunningpb.Operation, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	project, location, err := regionOf(r.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("cluster", r.GetClusterId()); err != nil {
		return nil, err
	}
	n := clusterName{project, location, r.GetClusterId()}
	in := r.GetCluster()
	var source clusterName
	if secondary {
		source, err = parseCluster(in.GetSecondaryConfig().GetPrimaryClusterName())
		if err != nil || source.Project != n.Project || source == n {
			return nil, status.Error(codes.InvalidArgument, "Provide a primary cluster in the same project.")
		}
		in = cloneCluster(in)
		in.ClusterType, in.SecondaryConfig = alloydbpb.Cluster_CLUSTER_TYPE_UNSPECIFIED, nil
	}
	c, password, err := newCluster(n, in, s.opts.Now(), randomUID())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	row := &clusterRow{c: c, initialPassword: password, admin: randomID()}
	if secondary {
		primary, err := s.loadClusterLocked(source)
		if err != nil {
			return nil, err
		}
		if primary.c.GetClusterType() != alloydbpb.Cluster_PRIMARY {
			return nil, status.Error(codes.FailedPrecondition, "The source cluster must be a primary.")
		}
		row.admin = primary.admin
		c.DatabaseVersion = primary.c.DatabaseVersion
		c.InitialUser = primary.c.InitialUser
		c.ClusterType = alloydbpb.Cluster_SECONDARY
		c.SecondaryConfig = &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: source.String()}
	}
	if r.GetValidateOnly() {
		return s.doneOpLocked(db, n, n.String(), "create", renderCluster(row))
	}
	if _, err := s.loadClusterLocked(n); err == nil {
		return nil, status.Errorf(codes.AlreadyExists, "Cluster %s already exists.", n.ID)
	} else if status.Code(err) != codes.NotFound {
		return nil, err
	}
	if err := s.saveClusterLocked(db, row); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, n.String(), "create", renderCluster(row))
}

func (s *Service) GetCluster(_ context.Context, r *alloydbpb.GetClusterRequest) (*alloydbpb.Cluster, error) {
	n, err := parseCluster(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.loadClusterLocked(n)
	if err != nil {
		return nil, err
	}
	out := renderCluster(row)
	if r.GetView() == alloydbpb.ClusterView_CLUSTER_VIEW_CONTINUOUS_BACKUP {
		out = s.clusterWithRecovery(out, n)
	}
	return out, nil
}

// ListClusters lists a region's clusters, or every region's with "-".
func (s *Service) ListClusters(_ context.Context, r *alloydbpb.ListClustersRequest) (*alloydbpb.ListClustersResponse, error) {
	project, location, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	prefix := "projects/" + project + "/locations/" + location + "/clusters/"
	if location == "-" {
		prefix = "projects/" + project + "/locations/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := s.listClustersLocked(db, prefix)
	out := &alloydbpb.ListClustersResponse{}
	for _, row := range rows {
		out.Clusters = append(out.Clusters, renderCluster(row))
	}
	return out, err
}

func (s *Service) UpdateCluster(ctx context.Context, r *alloydbpb.UpdateClusterRequest) (*longrunningpb.Operation, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	n, err := parseCluster(r.GetCluster().GetName())
	if err != nil {
		return nil, err
	}
	paths := maskPaths(r.GetUpdateMask().GetPaths(), r.GetCluster(), updatableCluster)
	if len(paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The update_mask in the request is empty, and the cluster sets no field to update.")
	}
	if err := checkMask(paths, updatableCluster); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.loadClusterLocked(n)
	if err != nil {
		return nil, err
	}
	old := cloneCluster(row.c)
	if applied := appliedPaths(paths); len(applied) > 0 {
		if err := rest.ApplyMask(row.c, r.GetCluster(), applied); err != nil {
			return nil, err
		}
	}
	if err := checkBackupConfig(row.c); err != nil {
		return nil, err
	}
	row.c.UpdateTime = timestamppb.New(s.opts.Now())
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if !r.GetValidateOnly() {
		if row.c.GetContinuousBackupConfig().GetEnabled() != old.GetContinuousBackupConfig().GetEnabled() {
			if rn := s.runs[n.String()]; rn.isReady() {
				if _, real := rn.pg.(*pgServer); real {
					s.mu.Unlock()
					backupCtx, cancel := context.WithTimeout(ctx, s.opts.StartTimeout)
					err := s.updateArchive(backupCtx, n, row)
					cancel()
					if err != nil {
						err = errors.Join(err, s.setArchiveEnabled(n, old.GetContinuousBackupConfig().GetEnabled()))
					}
					s.mu.Lock()
					if err != nil {
						return nil, status.Error(codes.FailedPrecondition, err.Error())
					}
				}
			}
		}
		if err := s.saveClusterLocked(db, row); err != nil {
			return nil, err
		}
	}
	return s.doneOpLocked(db, n, n.String(), "update", renderCluster(row))
}

func (s *Service) DeleteCluster(_ context.Context, r *alloydbpb.DeleteClusterRequest) (*longrunningpb.Operation, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	n, err := parseCluster(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	row, err := s.loadClusterLocked(n)
	var insts []*alloydbpb.Instance
	if err == nil {
		insts, err = s.clusterInstancesLocked(n)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if len(insts) > 0 && !r.GetForce() {
		return nil, status.Errorf(codes.FailedPrecondition, "Cluster %s still has %d instance(s). Delete them first, or delete the cluster with force.", n.ID, len(insts))
	}
	if r.GetValidateOnly() {
		return s.doneOp(n, n.String(), "delete", &emptypb.Empty{})
	}
	for _, inst := range insts {
		if inst.InstanceType == alloydbpb.Instance_READ_POOL {
			if err := s.stopPool(n, inst, true); err != nil {
				return nil, err
			}
		}
	}
	if err := s.stopServer(n); err != nil {
		return nil, err
	}
	if err := dbserver.Remove(context.Background(), s.opts.Runtime, s.containerName(n), s.clusterDir(n), imageFor(row.c.DatabaseVersion)); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Remove cluster data: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	for _, i := range insts {
		delete(s.targets, connectorDNS(i.Uid))
		if _, err := db.Exec(`DELETE FROM alloydb_instances WHERE name = ?`, i.Name); err != nil {
			return nil, err
		}
	}
	if _, err := db.Exec(`DELETE FROM alloydb_clusters WHERE name = ?`, row.c.Name); err != nil {
		return nil, err
	}
	if _, err := db.Exec("DELETE FROM alloydb_cas WHERE uid = ?", row.c.Uid); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, n.String(), "delete", &emptypb.Empty{})
}

func (s *Service) doneOp(n clusterName, target, verb string, res proto.Message) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, target, verb, res)
}

// RestoreCluster creates a cluster from a backup, with the data the backup
// holds.
func (s *Service) RestoreCluster(ctx context.Context, r *alloydbpb.RestoreClusterRequest) (*longrunningpb.Operation, error) {
	project, location, err := regionOf(r.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("cluster", r.GetClusterId()); err != nil {
		return nil, err
	}
	if r.GetContinuousBackupSource() != nil {
		return s.restoreContinuous(ctx, clusterName{project, location, r.GetClusterId()}, r)
	}
	if r.GetBackupSource() == nil {
		return nil, status.Error(codes.InvalidArgument, "Provide backup_source or continuous_backup_source.")
	}
	bn, err := parseBackup(r.GetBackupSource().GetBackupName())
	if err != nil {
		return nil, err
	}
	n := clusterName{project, location, r.GetClusterId()}
	s.mu.Lock()
	defer s.mu.Unlock()
	backup, err := s.loadBackupLocked(bn)
	if err != nil {
		return nil, err
	}
	if backup.State != alloydbpb.Backup_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "Backup %s is %v: wait until it's READY to restore it.", bn.ID, backup.State)
	}
	in := proto.Clone(r.GetCluster())
	cluster, _ := in.(*alloydbpb.Cluster)
	if cluster == nil {
		cluster = &alloydbpb.Cluster{}
	}
	switch cluster.DatabaseVersion {
	case alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED:
		cluster.DatabaseVersion = backup.DatabaseVersion
	case backup.DatabaseVersion:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "Backup %s was taken on %v. Restore it to a cluster with the same database_version.", bn.ID, backup.DatabaseVersion)
	}
	c, password, err := newCluster(n, cluster, s.opts.Now(), randomUID())
	if err != nil {
		return nil, err
	}
	c.Source = &alloydbpb.Cluster_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: backup.Name, BackupUid: backup.Uid}}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	row := &clusterRow{c: c, initialPassword: password, admin: randomID()}
	if r.GetValidateOnly() {
		return s.doneOpLocked(db, n, n.String(), "restore", renderCluster(row))
	}
	if _, err := s.loadClusterLocked(n); err == nil {
		return nil, status.Errorf(codes.AlreadyExists, "Cluster %s already exists.", n.ID)
	} else if status.Code(err) != codes.NotFound {
		return nil, err
	}
	dump, err := os.ReadFile(s.backupDir(bn) + "/dump.sql")
	if err != nil {
		log.Printf("alloydb: backup %s holds no data (%v): cluster %s starts empty", bn.ID, err, n.ID)
	} else {
		if err := os.MkdirAll(s.clusterDir(n), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(s.restoreFile(n), dump, 0o644); err != nil {
			return nil, err
		}
	}
	if err := s.saveClusterLocked(db, row); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, n.String(), "restore", renderCluster(row))
}

// ---- Instances ----

func (s *Service) CreateInstance(ctx context.Context, r *alloydbpb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	return s.createInstance(ctx, r, false)
}

func (s *Service) createInstance(_ context.Context, r *alloydbpb.CreateInstanceRequest, secondary bool) (*longrunningpb.Operation, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	cn, err := parseCluster(r.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("instance", r.GetInstanceId()); err != nil {
		return nil, err
	}
	in := r.GetInstance()
	if secondary {
		in = cloneInstance(in)
		in.InstanceType = alloydbpb.Instance_PRIMARY
	}
	inst, err := newInstance(cn, r.GetInstanceId(), in, s.opts.Now(), randomUID())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, status.Error(codes.Unavailable, "gcp-local is stopping.")
	}
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		return nil, err
	}
	if secondary {
		if row.c.GetClusterType() != alloydbpb.Cluster_SECONDARY {
			return nil, status.Error(codes.FailedPrecondition, "The cluster must be a secondary.")
		}
		source := row.c.GetSecondaryConfig().GetPrimaryClusterName()
		if !s.runs[source].isReady() {
			return nil, status.Error(codes.FailedPrecondition, "The source cluster must have a ready primary.")
		}
		inst.InstanceType = alloydbpb.Instance_SECONDARY
	} else if inst.InstanceType == alloydbpb.Instance_PRIMARY && row.c.GetClusterType() == alloydbpb.Cluster_SECONDARY {
		return nil, status.Error(codes.FailedPrecondition, "Use CreateSecondaryInstance for a secondary cluster.")
	}
	db, err := s.db(cn.Project)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadInstanceLocked(cn, r.GetInstanceId()); err == nil {
		return nil, status.Errorf(codes.AlreadyExists, "Instance %s already exists in cluster %s.", r.GetInstanceId(), cn.ID)
	} else if status.Code(err) != codes.NotFound {
		return nil, err
	}
	primary, err := s.primaryLocked(cn)
	if err != nil {
		return nil, err
	}
	if inst.InstanceType != alloydbpb.Instance_READ_POOL && primary != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Cluster %s already has a primary instance, %s. A cluster has one.", cn.ID, primary.Name[strings.LastIndex(primary.Name, "/")+1:])
	}
	if inst.InstanceType == alloydbpb.Instance_READ_POOL && (primary == nil || primary.State != alloydbpb.Instance_READY) {
		return nil, status.Errorf(codes.FailedPrecondition, "Cluster %s has no READY primary instance. Wait until the primary instance is READY (create it first if it doesn't exist), then create the read pool.", cn.ID)
	}
	if inst.InstanceType == alloydbpb.Instance_READ_POOL {
		if err := s.checkPoolSizeLocked(cn, inst); err != nil {
			return nil, err
		}
	}
	if r.GetValidateOnly() {
		return s.doneOpLocked(db, cn, inst.Name, "create", s.renderInstanceLocked(cn, row, inst))
	}

	if err := s.saveInstanceLocked(db, inst); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, cn, inst.Name, "create")
	if err != nil {
		return nil, err
	}
	// The goroutine finishes its own copy, not the one being served.
	opCopy := proto.Clone(op).(*longrunningpb.Operation)
	done := func(err error) { s.finishCreate(cn, inst, opCopy, err) }
	if inst.InstanceType == alloydbpb.Instance_READ_POOL {
		s.launchPool(cn, row, inst, done)
	} else {
		s.launch(cn, row, inst, done)
	}
	return op, nil
}

// finishCreate marks a new primary instance READY once its server is up, or
// removes it when the server couldn't start.
func (s *Service) finishCreate(cn clusterName, created *alloydbpb.Instance, op *longrunningpb.Operation, upErr error) {
	if s.ctx.Err() != nil {
		return // gcp-local is stopping; the next start removes the half-made instance
	}
	name := created.Name
	if upErr != nil {
		if created.InstanceType == alloydbpb.Instance_READ_POOL {
			s.stopPool(cn, created, true)
		} else {
			s.stopServer(cn)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(cn.Project)
	if err != nil {
		return
	}
	_, id, _ := parseChild(name, "instances")
	inst, err := s.loadInstanceLocked(cn, id)
	if err != nil {
		s.FinishLocked(db, op, nil, status.Newf(codes.Aborted, "Instance %s was deleted before it finished being created.", id))
		return
	}
	if upErr != nil {
		db.Exec(`DELETE FROM alloydb_instances WHERE name = ?`, name)
		s.FinishLocked(db, op, nil, status.Newf(codes.FailedPrecondition, "Instance %s couldn't be created: %v", id, upErr))
		return
	}
	inst.State = alloydbpb.Instance_READY
	if rn := s.runs[inst.Name]; rn.isReady() {
		inst.IpAddress = rn.addr
	} else if rn := s.runs[cn.String()]; rn.isReady() {
		inst.IpAddress = rn.clientAddr
	}
	inst.UpdateTime = timestamppb.New(s.opts.Now())
	s.saveInstanceLocked(db, inst)
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		s.FinishLocked(db, op, nil, status.Newf(codes.Aborted, "Cluster %s was deleted before instance %s was created.", cn.ID, id))
		return
	}
	s.FinishLocked(db, op, s.renderInstanceLocked(cn, row, inst), nil)
}

func (s *Service) GetInstance(_ context.Context, r *alloydbpb.GetInstanceRequest) (*alloydbpb.Instance, error) {
	cn, id, err := parseChild(r.GetName(), "instances")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		return nil, err
	}
	inst, err := s.loadInstanceLocked(cn, id)
	if err != nil {
		return nil, err
	}
	return s.renderInstanceLocked(cn, row, inst), nil
}

// ListInstances lists a cluster's instances, or a region's with "-" as the
// cluster.
func (s *Service) ListInstances(_ context.Context, r *alloydbpb.ListInstancesRequest) (*alloydbpb.ListInstancesResponse, error) {
	p := strings.Split(r.GetParent(), "/")
	if len(p) != 6 || p[4] != "clusters" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/REGION/clusters/CLUSTER_ID.", r.GetParent())
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	if err != nil {
		return nil, err
	}
	prefix := strings.Join(p[:4], "/") + "/clusters/"
	if p[5] != "-" {
		cn, err := parseCluster(r.GetParent())
		if err != nil {
			return nil, err
		}
		prefix = cn.String() + "/instances/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	insts, err := s.listInstancesLocked(db, prefix)
	if err != nil {
		return nil, err
	}
	out := &alloydbpb.ListInstancesResponse{}
	for _, inst := range insts {
		cn, _, err := parseChild(inst.Name, "instances")
		if err != nil || (location != "-" && cn.Location != location) {
			continue
		}
		row, err := s.loadClusterLocked(cn)
		if err != nil {
			continue
		}
		out.Instances = append(out.Instances, s.renderInstanceLocked(cn, row, inst))
	}
	return out, nil
}

func (s *Service) UpdateInstance(ctx context.Context, r *alloydbpb.UpdateInstanceRequest) (*longrunningpb.Operation, error) {
	cn, id, err := parseChild(r.GetInstance().GetName(), "instances")
	if err != nil {
		return nil, err
	}
	paths := maskPaths(r.GetUpdateMask().GetPaths(), r.GetInstance(), updatableInstance)
	if len(paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The update_mask in the request is empty, and the instance sets no field to update.")
	}
	if err := checkMask(paths, updatableInstance); err != nil {
		return nil, err
	}
	s.topology.Lock()
	defer s.topology.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		return nil, err
	}
	inst, err := s.loadInstanceLocked(cn, id)
	if err != nil {
		return nil, err
	}
	if inst.State != alloydbpb.Instance_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v: wait until it's READY to update it.", id, inst.State)
	}
	if inst.InstanceType == alloydbpb.Instance_PRIMARY && slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(p, "read_pool_config") }) {
		return nil, status.Error(codes.InvalidArgument, "read_pool_config is for READ_POOL instances. A PRIMARY instance doesn't have it.")
	}
	previous := cloneInstance(inst)
	if err := rest.ApplyMask(inst, r.GetInstance(), paths); err != nil {
		return nil, err
	}
	if inst.InstanceType == alloydbpb.Instance_READ_POOL {
		if err := s.checkPoolSizeLocked(cn, inst); err != nil {
			return nil, err
		}
	}
	flagsChanged := !maps.Equal(inst.GetDatabaseFlags(), previous.GetDatabaseFlags())
	if flagsChanged {
		if _, err := flagArgs(inst.GetDatabaseFlags()); err != nil {
			return nil, err
		}
	}
	if err := checkCPUCount(inst.GetMachineConfig().GetCpuCount()); err != nil {
		return nil, err
	}
	inst.UpdateTime = timestamppb.New(s.opts.Now())
	db, err := s.db(cn.Project)
	if err != nil {
		return nil, err
	}
	if !r.GetValidateOnly() {
		restart := inst.GetMachineConfig().GetCpuCount() != previous.GetMachineConfig().GetCpuCount() ||
			inst.GetReadPoolConfig().GetNodeCount() != previous.GetReadPoolConfig().GetNodeCount() ||
			inst.GetDatabaseFlags()["max_connections"] != previous.GetDatabaseFlags()["max_connections"]
		if restart {
			if err := s.reconfigureLocked(ctx, cn, row, previous, inst); err != nil {
				return nil, err
			}
		} else if flagsChanged {
			s.mu.Unlock()
			err := s.reloadFlags(ctx, cn, inst)
			if err != nil {
				err = errors.Join(err, s.reloadFlags(context.WithoutCancel(ctx), cn, previous))
			}
			s.mu.Lock()
			if err != nil {
				return nil, status.Error(codes.FailedPrecondition, err.Error())
			}
		}
		if err := s.saveInstanceLocked(db, inst); err != nil {
			return nil, err
		}
	}
	return s.doneOpLocked(db, cn, inst.Name, "update", s.renderInstanceLocked(cn, row, inst))
}

func (s *Service) DeleteInstance(_ context.Context, r *alloydbpb.DeleteInstanceRequest) (*longrunningpb.Operation, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	cn, id, err := parseChild(r.GetName(), "instances")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	inst, err := s.loadInstanceLocked(cn, id)
	var insts []*alloydbpb.Instance
	if err == nil {
		insts, err = s.clusterInstancesLocked(cn)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if inst.InstanceType != alloydbpb.Instance_READ_POOL && len(insts) > 1 {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is the primary and the cluster still has read pool instances. Delete them first.", id)
	}
	if r.GetValidateOnly() {
		return s.doneOp(cn, inst.Name, "delete", &emptypb.Empty{})
	}
	if inst.InstanceType == alloydbpb.Instance_READ_POOL {
		if err := s.stopPool(cn, inst, true); err != nil {
			return nil, err
		}
	} else {
		// The server goes; the cluster's data stays for the next primary.
		if err := s.stopServer(cn); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(cn.Project)
	if err != nil {
		return nil, err
	}
	delete(s.targets, connectorDNS(inst.Uid))
	if _, err := db.Exec(`DELETE FROM alloydb_instances WHERE name = ?`, inst.Name); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, cn, inst.Name, "delete", &emptypb.Empty{})
}

// readyInstance runs an operation on a READY instance that changes nothing in
// gcp-local: its server keeps running, and the operation is done at once.
func (s *Service) readyInstance(name, verb, primaryOnly string) (*longrunningpb.Operation, error) {
	cn, id, err := parseChild(name, "instances")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		return nil, err
	}
	inst, err := s.loadInstanceLocked(cn, id)
	if err != nil {
		return nil, err
	}
	if inst.State != alloydbpb.Instance_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v: wait until it's READY.", id, inst.State)
	}
	if primaryOnly != "" && inst.InstanceType != alloydbpb.Instance_PRIMARY {
		return nil, status.Errorf(codes.FailedPrecondition, "%s applies to the primary instance. %s is a %v instance.", primaryOnly, id, inst.InstanceType)
	}
	db, err := s.db(cn.Project)
	if err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, cn, inst.Name, verb, s.renderInstanceLocked(cn, row, inst))
}

// FailoverInstance finishes at once: one server serves the primary, so there
// is nothing to fail over to.
func (s *Service) FailoverInstance(_ context.Context, r *alloydbpb.FailoverInstanceRequest) (*longrunningpb.Operation, error) {
	return s.readyInstance(r.GetName(), "failover", "Failover")
}

// RestartInstance finishes at once and keeps the server running.
func (s *Service) RestartInstance(_ context.Context, r *alloydbpb.RestartInstanceRequest) (*longrunningpb.Operation, error) {
	return s.readyInstance(r.GetName(), "restart", "")
}

// InjectFault finishes at once without injecting anything.
func (s *Service) InjectFault(_ context.Context, r *alloydbpb.InjectFaultRequest) (*longrunningpb.Operation, error) {
	return s.readyInstance(r.GetName(), "injectFault", "")
}

// GetConnectionInfo is where clients connect: the host and port of the
// cluster's server, in both address fields.
func (s *Service) GetConnectionInfo(_ context.Context, r *alloydbpb.GetConnectionInfoRequest) (*alloydbpb.ConnectionInfo, error) {
	cn, id, err := parseChild(r.GetParent(), "instances")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		return nil, err
	}
	stored, err := s.loadInstanceLocked(cn, id)
	if err != nil {
		return nil, err
	}
	inst := s.renderInstanceLocked(cn, row, stored)
	if inst.State != alloydbpb.Instance_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v, so it has no address yet. Wait until it's READY.", id, inst.State)
	}
	s.targets[connectorDNS(inst.Uid)] = connectorTarget{name: inst.Name, uid: inst.Uid, clusterUID: row.c.Uid}
	return &alloydbpb.ConnectionInfo{
		Name: r.GetParent() + "/connectionInfo", IpAddress: inst.IpAddress, PublicIpAddress: inst.PublicIpAddress, InstanceUid: inst.Uid,
	}, nil
}

// ---- Users ----

func userName(cn clusterName, user string) string { return cn.String() + "/users/" + user }

func userOf(cn clusterName, a Account) *alloydbpb.User {
	typ := alloydbpb.User_ALLOYDB_BUILT_IN
	if a.IAM {
		typ = alloydbpb.User_ALLOYDB_IAM_USER
	}
	return &alloydbpb.User{Name: userName(cn, a.Name), DatabaseRoles: a.Roles, UserType: typ}
}

func (s *Service) pgFor(ctx context.Context, cn clusterName) (Postgres, error) {
	s.mu.Lock()
	_, err := s.loadClusterLocked(cn)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.server(ctx, cn)
}

// userErr turns a server's error for a user or role into an API error.
func userErr(err error, what string) error {
	switch {
	case errors.Is(err, cloudsql.ErrExists):
		return status.Errorf(codes.AlreadyExists, "%s already exists.", what)
	case errors.Is(err, cloudsql.ErrNotFound):
		return status.Errorf(codes.NotFound, "%s doesn't exist.", what)
	}
	return status.Errorf(codes.Internal, "The server refused the change: %v", err)
}

func (s *Service) ListUsers(ctx context.Context, r *alloydbpb.ListUsersRequest) (*alloydbpb.ListUsersResponse, error) {
	cn, err := parseCluster(r.GetParent())
	if err != nil {
		return nil, err
	}
	pg, err := s.pgFor(ctx, cn)
	if err != nil {
		return nil, err
	}
	accounts, err := pg.Accounts(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Couldn't list the users: %v", err)
	}
	out := &alloydbpb.ListUsersResponse{}
	for _, a := range accounts {
		out.Users = append(out.Users, userOf(cn, a))
	}
	return out, nil
}

func (s *Service) GetUser(ctx context.Context, r *alloydbpb.GetUserRequest) (*alloydbpb.User, error) {
	cn, id, err := parseChild(r.GetName(), "users")
	if err != nil {
		return nil, err
	}
	pg, err := s.pgFor(ctx, cn)
	if err != nil {
		return nil, err
	}
	a, err := account(ctx, pg, id)
	if err != nil {
		return nil, err
	}
	return userOf(cn, a), nil
}

func account(ctx context.Context, pg Postgres, name string) (Account, error) {
	accounts, err := pg.Accounts(ctx)
	if err != nil {
		return Account{}, status.Errorf(codes.Internal, "Couldn't read the user: %v", err)
	}
	for _, a := range accounts {
		if a.Name == name {
			return a, nil
		}
	}
	return Account{}, status.Errorf(codes.NotFound, "User %s doesn't exist.", name)
}

func (s *Service) CreateUser(ctx context.Context, r *alloydbpb.CreateUserRequest) (*alloydbpb.User, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	cn, err := parseCluster(r.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkNewUser(r.GetUserId(), r.GetUser()); err != nil {
		return nil, err
	}
	pg, err := s.pgFor(ctx, cn)
	if err != nil {
		return nil, err
	}
	id, roles := r.GetUserId(), r.GetUser().GetDatabaseRoles()
	if r.GetValidateOnly() {
		return userOf(cn, Account{Name: id, Roles: roles, IAM: r.GetUser().GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER}), nil
	}
	password := r.GetUser().GetPassword()
	iam := r.GetUser().GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER
	var sql *pgServer
	if iam {
		var ok bool
		sql, ok = pg.(*pgServer)
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "IAM database users require a PostgreSQL server.")
		}
		password = s.iamPassword(id)
	}
	if err := pg.CreateUser(ctx, id, password); err != nil {
		return nil, userErr(err, "User "+id)
	}
	if iam {
		if err := sql.exec(ctx, "COMMENT ON ROLE %I IS %L", id, iamRoleComment); err != nil {
			pg.DeleteUser(ctx, id)
			return nil, userErr(err, "User "+id)
		}
	}
	for _, role := range roles {
		if err := pg.Grant(ctx, role, id); err != nil {
			pg.DeleteUser(ctx, id) // the user isn't made without its roles
			if errors.Is(err, cloudsql.ErrNotFound) {
				return nil, status.Errorf(codes.InvalidArgument, "Role %s doesn't exist. Use alloydbsuperuser, or a role you created.", role)
			}
			return nil, userErr(err, "Role "+role)
		}
	}
	a, err := account(ctx, pg, id)
	if err != nil {
		return nil, err
	}
	return userOf(cn, a), nil
}

// updatableUser are the fields of a user an update may change.
var updatableUser = []string{"password", "database_roles"}

func (s *Service) UpdateUser(ctx context.Context, r *alloydbpb.UpdateUserRequest) (*alloydbpb.User, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	cn, id, err := parseChild(r.GetUser().GetName(), "users")
	if err != nil {
		return nil, err
	}
	paths := maskPaths(r.GetUpdateMask().GetPaths(), r.GetUser(), updatableUser)
	if len(paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The update_mask in the request is empty, and the user sets no field to update.")
	}
	if err := checkMask(paths, updatableUser); err != nil {
		return nil, err
	}
	if err := checkUserType(r.GetUser()); err != nil {
		return nil, err
	}
	pg, err := s.pgFor(ctx, cn)
	if err != nil {
		return nil, err
	}
	cur, err := account(ctx, pg, id)
	if err != nil {
		return nil, err
	}
	if r.GetValidateOnly() {
		return userOf(cn, cur), nil
	}
	if slices.Contains(paths, "password") && cur.IAM {
		return nil, status.Error(codes.InvalidArgument, "IAM database users cannot have a password.")
	}
	if slices.Contains(paths, "password") {
		if err := pg.SetPassword(ctx, id, r.GetUser().GetPassword()); err != nil {
			return nil, userErr(err, "User "+id)
		}
	}
	if slices.Contains(paths, "database_roles") {
		grant, revoke := roleChanges(cur.Roles, r.GetUser().GetDatabaseRoles(), r.GetUser().GetKeepExtraRoles())
		for _, role := range grant {
			if err := pg.Grant(ctx, role, id); err != nil {
				if errors.Is(err, cloudsql.ErrNotFound) {
					return nil, status.Errorf(codes.InvalidArgument, "Role %s doesn't exist. Use alloydbsuperuser, or a role you created.", role)
				}
				return nil, userErr(err, "Role "+role)
			}
		}
		for _, role := range revoke {
			if err := pg.Revoke(ctx, role, id); err != nil {
				return nil, userErr(err, "Role "+role)
			}
		}
	}
	a, err := account(ctx, pg, id)
	if err != nil {
		return nil, err
	}
	return userOf(cn, a), nil
}

func (s *Service) DeleteUser(ctx context.Context, r *alloydbpb.DeleteUserRequest) (*emptypb.Empty, error) {
	s.topology.Lock()
	defer s.topology.Unlock()
	cn, id, err := parseChild(r.GetName(), "users")
	if err != nil {
		return nil, err
	}
	pg, err := s.pgFor(ctx, cn)
	if err != nil {
		return nil, err
	}
	if _, err := account(ctx, pg, id); err != nil {
		return nil, err
	}
	if r.GetValidateOnly() {
		return &emptypb.Empty{}, nil
	}
	if err := pg.DeleteUser(ctx, id); err != nil {
		return nil, userErr(err, "User "+id)
	}
	return &emptypb.Empty{}, nil
}

// ---- Backups ----

func (s *Service) CreateBackup(ctx context.Context, r *alloydbpb.CreateBackupRequest) (*longrunningpb.Operation, error) {
	return s.createBackup(ctx, r, false)
}

func (s *Service) createBackup(_ context.Context, r *alloydbpb.CreateBackupRequest, scheduled bool) (*longrunningpb.Operation, error) {
	project, location, err := regionOf(r.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("backup", r.GetBackupId()); err != nil {
		return nil, err
	}
	bn := backupName{project, location, r.GetBackupId()}
	cn, err := parseCluster(r.GetBackup().GetClusterName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, status.Error(codes.Unavailable, "gcp-local is stopping.")
	}
	row, err := s.loadClusterLocked(cn)
	if err != nil {
		return nil, err
	}
	b, err := newBackup(bn, r.GetBackup(), row.c, s.opts.Now(), randomUID())
	if err != nil {
		return nil, err
	}
	if scheduled {
		b.Type = alloydbpb.Backup_AUTOMATED
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadBackupLocked(bn); err == nil {
		return nil, status.Errorf(codes.AlreadyExists, "Backup %s already exists.", bn.ID)
	} else if status.Code(err) != codes.NotFound {
		return nil, err
	}
	rn := s.runs[cn.String()]
	if rn == nil || (scheduled && !rn.isReady()) {
		return nil, status.Errorf(codes.FailedPrecondition, "Cluster %s has no running primary instance, so there's no data to back up. Create the primary instance first.", cn.ID)
	}
	if r.GetValidateOnly() {
		return s.doneOpLocked(db, cn, bn.String(), "create", b)
	}
	if err := s.saveBackupLocked(db, b); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, clusterName{project, location, ""}, bn.String(), "create")
	if err != nil {
		return nil, err
	}
	opCopy := proto.Clone(op).(*longrunningpb.Operation)
	image, admin := imageFor(row.c.DatabaseVersion), row.admin
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.finishBackup(cn, bn, rn, image, admin, opCopy)
	}()
	return op, nil
}

// finishBackup copies the cluster's data into the backup, and marks it READY.
// A backup whose data couldn't be copied is READY too, so tooling that makes
// backups keeps working; restoring it gives an empty cluster, and the backup's
// annotations say why.
func (s *Service) finishBackup(cn clusterName, bn backupName, rn *run, image, admin string, op *longrunningpb.Operation) {
	var size int64
	var dumpErr error
	select {
	case <-rn.ready:
		dumpErr = rn.err
	case <-s.ctx.Done():
		return
	}
	if dumpErr == nil {
		size, dumpErr = s.dump(s.ctx, cn, bn, image, rn.addr, admin)
	}
	if s.ctx.Err() != nil {
		return // the next start removes the half-made backup
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(bn.Project)
	if err != nil {
		return
	}
	b, err := s.loadBackupLocked(bn)
	if err != nil {
		s.FinishLocked(db, op, nil, status.Newf(codes.Aborted, "Backup %s was deleted before it finished being created.", bn.ID))
		return
	}
	if b.Annotations == nil {
		b.Annotations = map[string]string{}
	}
	if dumpErr != nil {
		log.Printf("alloydb: backup %s holds no data: %v", bn.ID, dumpErr)
		b.Annotations[dataNote] = "not copied: " + dumpErr.Error()
	} else {
		b.Annotations[dataNote] = "copied"
	}
	if dumpErr != nil && b.Type == alloydbpb.Backup_AUTOMATED {
		b.State = alloydbpb.Backup_FAILED
		b.UpdateTime = timestamppb.New(s.opts.Now())
		s.saveBackupLocked(db, b)
		s.FinishLocked(db, op, nil, status.New(codes.FailedPrecondition, dumpErr.Error()))
		return
	}
	b.State, b.SizeBytes = alloydbpb.Backup_READY, size
	b.UpdateTime, b.CreateCompletionTime = timestamppb.New(s.opts.Now()), timestamppb.New(s.opts.Now())
	s.saveBackupLocked(db, b)
	s.FinishLocked(db, op, renderBackup(b), nil)
}

func renderBackup(b *alloydbpb.Backup) *alloydbpb.Backup {
	out := cloneBackup(b)
	out.Etag = ""
	out.Etag = etagOf(out)
	return out
}

func (s *Service) GetBackup(_ context.Context, r *alloydbpb.GetBackupRequest) (*alloydbpb.Backup, error) {
	bn, err := parseBackup(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.loadBackupLocked(bn)
	if err != nil {
		return nil, err
	}
	return renderBackup(b), nil
}

// ListBackups lists a region's backups, or every region's with "-".
func (s *Service) ListBackups(_ context.Context, r *alloydbpb.ListBackupsRequest) (*alloydbpb.ListBackupsResponse, error) {
	project, location, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	prefix := "projects/" + project + "/locations/" + location + "/backups/"
	if location == "-" {
		prefix = "projects/" + project + "/locations/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	backups, err := s.listBackupsLocked(db, prefix)
	out := &alloydbpb.ListBackupsResponse{}
	for _, b := range backups {
		out.Backups = append(out.Backups, renderBackup(b))
	}
	return out, err
}

// updatableBackup are the fields of a backup an update may change.
var updatableBackup = []string{"labels", "annotations", "description", "display_name", "expiry_time", "expiry_quantity"}

func (s *Service) UpdateBackup(_ context.Context, r *alloydbpb.UpdateBackupRequest) (*longrunningpb.Operation, error) {
	bn, err := parseBackup(r.GetBackup().GetName())
	if err != nil {
		return nil, err
	}
	paths := maskPaths(r.GetUpdateMask().GetPaths(), r.GetBackup(), updatableBackup)
	if len(paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The update_mask in the request is empty, and the backup sets no field to update.")
	}
	if err := checkMask(paths, updatableBackup); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.loadBackupLocked(bn)
	if err != nil {
		return nil, err
	}
	if err := rest.ApplyMask(b, r.GetBackup(), paths); err != nil {
		return nil, err
	}
	b.UpdateTime = timestamppb.New(s.opts.Now())
	db, err := s.db(bn.Project)
	if err != nil {
		return nil, err
	}
	if !r.GetValidateOnly() {
		if err := s.saveBackupLocked(db, b); err != nil {
			return nil, err
		}
	}
	return s.doneOpLocked(db, clusterName{bn.Project, bn.Location, ""}, bn.String(), "update", renderBackup(b))
}

func (s *Service) DeleteBackup(_ context.Context, r *alloydbpb.DeleteBackupRequest) (*longrunningpb.Operation, error) {
	bn, err := parseBackup(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.loadBackupLocked(bn)
	if err != nil {
		return nil, err
	}
	if b.State == alloydbpb.Backup_CREATING {
		return nil, status.Errorf(codes.FailedPrecondition, "Backup %s is still being created. Wait until it's READY to delete it.", bn.ID)
	}
	db, err := s.db(bn.Project)
	if err != nil {
		return nil, err
	}
	if !r.GetValidateOnly() {
		if _, err := db.Exec(`DELETE FROM alloydb_backups WHERE name = ?`, bn.String()); err != nil {
			return nil, err
		}
		os.RemoveAll(s.backupDir(bn))
	}
	return s.doneOpLocked(db, clusterName{bn.Project, bn.Location, ""}, bn.String(), "delete", &emptypb.Empty{})
}

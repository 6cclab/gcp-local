package dataproc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const clusters = "clusters"

func (s *Service) clusterState(c *pb.Cluster, state pb.ClusterStatus_State, details string) {
	if c.Status != nil {
		c.StatusHistory = append(c.StatusHistory, c.Status)
	}
	c.Status = &pb.ClusterStatus{State: state, Detail: details, StateStartTime: now(s)}
}

func workerCount(c *pb.Cluster) int {
	return int(c.GetConfig().GetWorkerConfig().GetNumInstances()) + int(c.GetConfig().GetSecondaryWorkerConfig().GetNumInstances())
}

func (s *Service) checkWorkers(c *pb.Cluster) error {
	if c.Config.GetWorkerConfig().GetNumInstances() < 0 || c.Config.GetSecondaryWorkerConfig().GetNumInstances() < 0 {
		return invalid("Worker counts must be nonnegative.")
	}
	if n := workerCount(c); n > s.opts.MaxWorkers {
		return invalid("Requested %d workers exceeds dataproc.max_workers (%d).", n, s.opts.MaxWorkers)
	} else if n == 0 && c.GetConfig().GetSoftwareConfig().GetProperties()["dataproc:dataproc.allow.zero.workers"] != "true" {
		return invalid("Zero workers requires dataproc:dataproc.allow.zero.workers=true.")
	}
	return nil
}

func clusterKey(project, region, id string) (string, string, error) {
	base, err := parent(project, region, false)
	if err != nil {
		return "", "", err
	}
	name, err := resource(base, clusters, id)
	return base, name, err
}

func (s *Service) CreateCluster(_ context.Context, r *pb.CreateClusterRequest) (*opb.Operation, error) {
	c := proto.CloneOf(r.GetCluster())
	if c == nil {
		return nil, invalid("Cluster is required.")
	}
	base, name, err := clusterKey(r.GetProjectId(), r.GetRegion(), c.GetClusterName())
	if err != nil {
		return nil, err
	}
	if c.ProjectId != "" && c.ProjectId != r.GetProjectId() {
		return nil, invalid("Cluster project must match the request project.")
	}
	c.ProjectId = r.GetProjectId()
	if c.Config == nil {
		c.Config = &pb.ClusterConfig{}
	}
	if c.Config.MasterConfig == nil {
		c.Config.MasterConfig = &pb.InstanceGroupConfig{NumInstances: 1}
	}
	if c.Config.MasterConfig.NumInstances == 0 {
		c.Config.MasterConfig.NumInstances = 1
	}
	if c.Config.MasterConfig.NumInstances != 1 {
		return nil, invalid("Only one Spark master is emulated.")
	}
	if c.Config.WorkerConfig == nil {
		c.Config.WorkerConfig = &pb.InstanceGroupConfig{}
		if c.GetConfig().GetSoftwareConfig().GetProperties()["dataproc:dataproc.allow.zero.workers"] != "true" {
			c.Config.WorkerConfig.NumInstances = 2
		}
	}
	if err := s.checkWorkers(c); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(c.ProjectId)
	if err != nil {
		return nil, err
	}
	key := requestKey(base, "createCluster", r.GetRequestId())
	if target, err := requestTarget(db, key); err != nil || target != "" {
		if err != nil {
			return nil, err
		}
		return operationByName(db, target)
	}
	if err := get(db, clusters, name, new(pb.Cluster)); status.Code(err) != codes.NotFound {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "Cluster %s already exists.", c.ClusterName)
	}
	c.ClusterUuid = s.opts.ID()
	c.Status, c.StatusHistory = nil, nil
	for _, bucket := range []struct {
		name   *string
		prefix string
	}{
		{&c.Config.ConfigBucket, "dataproc-staging-"},
		{&c.Config.TempBucket, "dataproc-temp-"},
	} {
		if *bucket.name == "" {
			*bucket.name = bucket.prefix + c.ClusterUuid
			if err := s.opts.Storage.EnsureBucket(c.ProjectId, *bucket.name, r.GetRegion()); err != nil {
				return nil, err
			}
		}
	}
	s.clusterState(c, pb.ClusterStatus_CREATING, "")
	return s.clusterOperation(db, base, name, key, "CREATE", c, nil, func(ctx context.Context, runtimeCluster *pb.Cluster) (proto.Message, error) {
		return runtimeCluster, s.opts.Runtime.Start(ctx, runtimeCluster, workerCount(runtimeCluster))
	}, pb.ClusterStatus_RUNNING)
}

func (s *Service) GetCluster(_ context.Context, r *pb.GetClusterRequest) (*pb.Cluster, error) {
	_, name, err := clusterKey(r.GetProjectId(), r.GetRegion(), r.GetClusterName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	c := new(pb.Cluster)
	return c, get(db, clusters, name, c)
}

func (s *Service) ListClusters(_ context.Context, r *pb.ListClustersRequest) (*pb.ListClustersResponse, error) {
	base, err := parent(r.GetProjectId(), r.GetRegion(), true)
	if err != nil {
		return nil, err
	}
	filter, err := parseFilter(r.GetFilter(), "status.state", "clusterName")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	items, err := list(db, clusters, base, func() *pb.Cluster { return new(pb.Cluster) }, func(c *pb.Cluster) bool {
		return filter.matches(c.Labels, map[string]string{"status.state": c.GetStatus().GetState().String(), "clusterName": c.ClusterName})
	})
	if err != nil {
		return nil, err
	}
	items, next, err := page(items, r.GetPageSize(), r.GetPageToken())
	return &pb.ListClustersResponse{Clusters: items, NextPageToken: next}, err
}

type clusterAction func(context.Context, *pb.Cluster) (proto.Message, error)

// clusterOperation persists the transitional state together with its operation.
func (s *Service) clusterOperation(db *sql.DB, base, name, key, action string, c *pb.Cluster, timeout *durationpb.Duration, work clusterAction, final pb.ClusterStatus_State) (*opb.Operation, error) {
	op, err := s.operation(base, &pb.ClusterOperationMetadata{ClusterName: c.ClusterName, ClusterUuid: c.ClusterUuid, OperationType: action, Labels: c.Labels,
		Status: &pb.ClusterOperationStatus{State: pb.ClusterOperationStatus_PENDING, StateStartTime: now(s)}})
	if err != nil {
		return nil, err
	}
	if err := transaction(db, func(tx *sql.Tx) error {
		if err := save(tx, clusters, name, c); err != nil {
			return err
		}
		if timeout != nil {
			if _, err := tx.Exec(`INSERT INTO dataproc_decommission VALUES(?,?) ON CONFLICT(name) DO UPDATE SET timeout=excluded.timeout`, name, timeout.String()); err != nil {
				return err
			}
		}
		if err := s.SaveLocked(tx, op); err != nil {
			return err
		}
		return saveRequest(tx, key, op.Name)
	}); err != nil {
		return nil, err
	}
	initial := proto.CloneOf(op)
	runtimeCluster := proto.CloneOf(c)
	s.launch(name, func(ctx context.Context) {
		res, runErr := work(ctx, runtimeCluster)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, name)
		switch {
		case runErr != nil:
			if action != "DIAGNOSE" {
				s.clusterState(runtimeCluster, pb.ClusterStatus_ERROR, runErr.Error())
				runErr = joinSave(runErr, save(db, clusters, name, runtimeCluster))
			}
		case action == "DELETE":
			runErr = transaction(db, func(tx *sql.Tx) error {
				if _, err := tx.Exec(`DELETE FROM dataproc_decommission WHERE name=?`, name); err != nil {
					return err
				}
				return remove(tx, clusters, name)
			})
		case action != "DIAGNOSE":
			s.clusterState(runtimeCluster, final, "")
			runErr = save(db, clusters, name, runtimeCluster)
		}
		metadata := new(pb.ClusterOperationMetadata)
		if err := op.Metadata.UnmarshalTo(metadata); err == nil {
			metadata.StatusHistory = append(metadata.StatusHistory, metadata.Status)
			metadata.Status = &pb.ClusterOperationStatus{State: pb.ClusterOperationStatus_DONE, StateStartTime: now(s)}
			if runErr != nil {
				metadata.Status.Details = runErr.Error()
			}
			_ = op.Metadata.MarshalFrom(metadata)
		}
		s.finish(db, op, res, runErr)
	})
	return initial, nil
}

func joinSave(runErr, saveErr error) error {
	if saveErr != nil {
		return fmt.Errorf("%w (save state: %v)", runErr, saveErr)
	}
	return runErr
}

func (s *Service) changeCluster(project, region, id, uuid, requestID, action string, change func(*pb.Cluster) (clusterAction, pb.ClusterStatus_State, *durationpb.Duration, error)) (*opb.Operation, error) {
	base, name, err := clusterKey(project, region, id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	key := requestKey(base, action, requestID)
	if target, err := requestTarget(db, key); err != nil || target != "" {
		if err != nil {
			return nil, err
		}
		return operationByName(db, target)
	}
	c := new(pb.Cluster)
	if err := get(db, clusters, name, c); err != nil {
		return nil, err
	}
	if uuid != "" && uuid != c.ClusterUuid {
		return nil, status.Error(codes.FailedPrecondition, "Cluster UUID does not match.")
	}
	if s.active[name] != nil {
		return nil, status.Error(codes.FailedPrecondition, "A cluster operation is already running.")
	}
	work, final, timeout, err := change(c)
	if err != nil {
		return nil, err
	}
	return s.clusterOperation(db, base, name, key, action, c, timeout, work, final)
}

func requireCluster(c *pb.Cluster, state pb.ClusterStatus_State) error {
	if c.GetStatus().GetState() != state {
		return status.Errorf(codes.FailedPrecondition, "Cluster %s is %s. Expected %s.", c.ClusterName, c.GetStatus().GetState(), state)
	}
	return nil
}

func (s *Service) UpdateCluster(_ context.Context, r *pb.UpdateClusterRequest) (*opb.Operation, error) {
	return s.changeCluster(r.GetProjectId(), r.GetRegion(), r.GetClusterName(), "", r.GetRequestId(), "UPDATE", func(c *pb.Cluster) (clusterAction, pb.ClusterStatus_State, *durationpb.Duration, error) {
		if err := requireCluster(c, pb.ClusterStatus_RUNNING); err != nil {
			return nil, 0, nil, err
		}
		previous := workerCount(c)
		patch := r.GetCluster()
		if patch == nil {
			return nil, 0, nil, invalid("Cluster is required.")
		}
		paths := r.GetUpdateMask().GetPaths()
		if len(paths) == 0 {
			return nil, 0, nil, invalid("Update mask is required.")
		}
		for _, field := range paths {
			switch field {
			case "labels":
				c.Labels = patch.Labels
			case "config.worker_config.num_instances", "config.workerConfig.numInstances":
				c.Config.WorkerConfig.NumInstances = patch.GetConfig().GetWorkerConfig().GetNumInstances()
			case "config.secondary_worker_config.num_instances", "config.secondaryWorkerConfig.numInstances":
				if c.Config.SecondaryWorkerConfig == nil {
					c.Config.SecondaryWorkerConfig = &pb.InstanceGroupConfig{}
				}
				c.Config.SecondaryWorkerConfig.NumInstances = patch.GetConfig().GetSecondaryWorkerConfig().GetNumInstances()
			default:
				return nil, 0, nil, invalid("Cannot update cluster field %q.", field)
			}
		}
		timeout := r.GetGracefulDecommissionTimeout()
		if timeout != nil && (!timeout.IsValid() || timeout.AsDuration() < 0) {
			return nil, 0, nil, invalid("Invalid graceful decommission timeout.")
		}
		if err := s.checkWorkers(c); err != nil {
			return nil, 0, nil, err
		}
		s.clusterState(c, pb.ClusterStatus_UPDATING, "")
		return func(ctx context.Context, c *pb.Cluster) (proto.Message, error) {
			if previous != workerCount(c) {
				return c, s.opts.Runtime.Resize(ctx, c, previous, workerCount(c))
			}
			return c, nil
		}, pb.ClusterStatus_RUNNING, timeout, nil
	})
}

func (s *Service) StartCluster(_ context.Context, r *pb.StartClusterRequest) (*opb.Operation, error) {
	return s.changeCluster(r.GetProjectId(), r.GetRegion(), r.GetClusterName(), r.GetClusterUuid(), r.GetRequestId(), "START", func(c *pb.Cluster) (clusterAction, pb.ClusterStatus_State, *durationpb.Duration, error) {
		if err := requireCluster(c, pb.ClusterStatus_STOPPED); err != nil {
			return nil, 0, nil, err
		}
		s.clusterState(c, pb.ClusterStatus_STARTING, "")
		return func(ctx context.Context, c *pb.Cluster) (proto.Message, error) {
			return c, s.opts.Runtime.Start(ctx, c, workerCount(c))
		}, pb.ClusterStatus_RUNNING, nil, nil
	})
}

func (s *Service) StopCluster(_ context.Context, r *pb.StopClusterRequest) (*opb.Operation, error) {
	return s.changeCluster(r.GetProjectId(), r.GetRegion(), r.GetClusterName(), r.GetClusterUuid(), r.GetRequestId(), "STOP", func(c *pb.Cluster) (clusterAction, pb.ClusterStatus_State, *durationpb.Duration, error) {
		if err := requireCluster(c, pb.ClusterStatus_RUNNING); err != nil {
			return nil, 0, nil, err
		}
		s.clusterState(c, pb.ClusterStatus_STOPPING, "")
		return func(ctx context.Context, c *pb.Cluster) (proto.Message, error) {
			return c, s.opts.Runtime.Stop(ctx, c.ClusterUuid)
		}, pb.ClusterStatus_STOPPED, nil, nil
	})
}

func (s *Service) DeleteCluster(_ context.Context, r *pb.DeleteClusterRequest) (*opb.Operation, error) {
	return s.changeCluster(r.GetProjectId(), r.GetRegion(), r.GetClusterName(), r.GetClusterUuid(), r.GetRequestId(), "DELETE", func(c *pb.Cluster) (clusterAction, pb.ClusterStatus_State, *durationpb.Duration, error) {
		s.clusterState(c, pb.ClusterStatus_DELETING, "")
		return func(ctx context.Context, c *pb.Cluster) (proto.Message, error) {
			return &emptypb.Empty{}, s.opts.Runtime.Stop(ctx, c.ClusterUuid)
		}, 0, nil, nil
	})
}

func (s *Service) DiagnoseCluster(_ context.Context, r *pb.DiagnoseClusterRequest) (*opb.Operation, error) {
	return s.changeCluster(r.GetProjectId(), r.GetRegion(), r.GetClusterName(), "", "", "DIAGNOSE", func(c *pb.Cluster) (clusterAction, pb.ClusterStatus_State, *durationpb.Duration, error) {
		id := s.opts.ID()
		return func(_ context.Context, c *pb.Cluster) (proto.Message, error) {
			path := "diagnostics/" + c.ClusterUuid + "/" + id + ".txt"
			report := fmt.Sprintf("Cluster: %s\nUUID: %s\nState: %s\nWorkers: %d\n", c.ClusterName, c.ClusterUuid, c.GetStatus().GetState(), workerCount(c))
			return &pb.DiagnoseClusterResults{OutputUri: "gs://" + c.Config.ConfigBucket + "/" + path},
				s.opts.Storage.WriteObject(c.Config.ConfigBucket, path, "text/plain", strings.NewReader(report))
		}, 0, nil, nil
	})
}

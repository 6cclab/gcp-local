package spanner

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (a *instanceAdmin) CreateInstanceConfig(_ context.Context, r *pb.CreateInstanceConfigRequest) (*longrunningpb.Operation, error) {
	s := a.s
	project := projectOf(r.GetParent())
	id := r.GetInstanceConfigId()
	if project == "" || r.GetParent() != "projects/"+project || !strings.HasPrefix(id, "custom-") || !resourceID.MatchString(id) || r.GetInstanceConfig() == nil {
		return nil, status.Error(codes.InvalidArgument, "A project, instance configuration, and ID starting with custom- are required.")
	}
	spec := proto.Clone(r.InstanceConfig).(*pb.InstanceConfig)
	spec.Name = r.Parent + "/instanceConfigs/" + id
	if spec.BaseConfig != "" && !strings.Contains(spec.BaseConfig, "/") {
		spec.BaseConfig = r.Parent + "/instanceConfigs/" + spec.BaseConfig
	}
	base, err := configFor(spec.BaseConfig, project)
	if err != nil {
		return nil, err
	}
	spec.ConfigType, spec.State = pb.InstanceConfig_USER_MANAGED, pb.InstanceConfig_READY
	spec.LeaderOptions = base.LeaderOptions
	supplied := slices.Clone(spec.Replicas)
	for _, replica := range base.Replicas {
		index := slices.IndexFunc(supplied, func(candidate *pb.ReplicaInfo) bool { return proto.Equal(candidate, replica) })
		if index >= 0 {
			supplied = slices.Delete(supplied, index, index+1)
			continue
		}
		spec.Replicas = append(spec.Replicas, replica)
	}
	if err := setConfigEtag(spec); err != nil {
		return nil, err
	}
	if !r.ValidateOnly {
		db, err := s.projectDB(project)
		if err != nil {
			return nil, err
		}
		if err := gcplocal.Record(db, spec.Name, spec, nil, nil, false); err != nil {
			return nil, err
		}
	}
	return s.ops.Complete(spec.Name, spec, &pb.CreateInstanceConfigMetadata{
		InstanceConfig: spec, Progress: a.configProgress(),
	})
}

func (a *instanceAdmin) UpdateInstanceConfig(ctx context.Context, r *pb.UpdateInstanceConfigRequest) (*longrunningpb.Operation, error) {
	a.s.snapMu.Lock()
	defer a.s.snapMu.Unlock()
	name := r.GetInstanceConfig().GetName()
	spec, err := a.GetInstanceConfig(ctx, &pb.GetInstanceConfigRequest{Name: name})
	if err != nil {
		return nil, err
	}
	if err := checkCustomConfig(spec, r.InstanceConfig.Etag); err != nil {
		return nil, err
	}
	if err := rest.ApplyMask(spec, r.InstanceConfig, r.GetUpdateMask().GetPaths(), "name", "base_config", "replicas", "etag", "config_type", "state"); err != nil {
		return nil, err
	}
	if err := setConfigEtag(spec); err != nil {
		return nil, err
	}
	if !r.ValidateOnly {
		db, err := a.s.resourceDB(name)
		if err != nil {
			return nil, err
		}
		if err := gcplocal.Record(db, name, spec, nil, nil, true); err != nil {
			return nil, err
		}
	}
	return a.s.ops.Complete(name, spec, &pb.UpdateInstanceConfigMetadata{InstanceConfig: spec, Progress: a.configProgress()})
}

func (a *instanceAdmin) DeleteInstanceConfig(ctx context.Context, r *pb.DeleteInstanceConfigRequest) (*emptypb.Empty, error) {
	a.s.snapMu.Lock()
	defer a.s.snapMu.Unlock()
	name := r.GetName()
	spec, err := a.GetInstanceConfig(ctx, &pb.GetInstanceConfigRequest{Name: name})
	if err != nil {
		return nil, err
	}
	if err := checkCustomConfig(spec, r.GetEtag()); err != nil {
		return nil, err
	}
	db, err := a.s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM spanner_instances WHERE json_extract(spec, '$.config')=?`, name).Scan(&count); err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance configuration %s is in use.", name)
	}
	if !r.GetValidateOnly() {
		if err := gcplocal.DeleteRecord(db, name); err != nil {
			return nil, err
		}
	}
	return &emptypb.Empty{}, nil
}

func checkCustomConfig(spec *pb.InstanceConfig, etag string) error {
	if spec.ConfigType != pb.InstanceConfig_USER_MANAGED {
		return status.Error(codes.FailedPrecondition, "Only user-managed instance configurations can be changed.")
	}
	if etag != "" && etag != spec.Etag {
		return status.Error(codes.Aborted, "The instance configuration etag does not match.")
	}
	return nil
}

func setConfigEtag(spec *pb.InstanceConfig) error {
	spec.Etag = ""
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(spec)
	if err != nil {
		return err
	}
	spec.Etag = fmt.Sprintf("%x", sha256.Sum256(raw))
	return nil
}

func (a *instanceAdmin) configProgress() *pb.OperationProgress {
	now := timestamppb.New(a.s.opts.Now())
	return &pb.OperationProgress{StartTime: now, EndTime: now, ProgressPercent: 100}
}

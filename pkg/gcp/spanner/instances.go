package spanner

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
)

// The emulator can't update an instance ("does not support updating
// instances"), and Terraform does it for any change to a label, a display
// name or a node count. So the instances that gcp-local records are the
// source of truth for what the instance admin API reads (GetInstance,
// ListInstances) and UpdateInstance changes. The emulator keeps its own copy,
// only so that databases and sessions have an instance to live in. Creating
// and deleting an instance, and everything about databases, are the
// emulator's.

// instanceAdmin serves GetInstance, ListInstances and UpdateInstance.
type instanceAdmin struct {
	instancepb.UnimplementedInstanceAdminServer
	s *Service
}

// operations serves GetOperation for the operations gcp-local makes
// (UpdateInstance's), and for any other, the emulator's.
type databaseAdmin struct {
	databasepb.UnimplementedDatabaseAdminServer
	s *Service
}

type operations struct {
	longrunningpb.UnimplementedOperationsServer
	s *Service
}

// loadInstance reads a recorded instance.
func (s *Service) loadInstance(name string) (*instancepb.Instance, error) {
	project := projectOf(name)
	if project == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid instance name %q.", name)
	}
	db, err := s.projectDB(project)
	if err != nil {
		return nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM spanner_instances WHERE name = ?`, name).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "Instance not found: %s", name)
	}
	if err != nil {
		return nil, err
	}
	inst := &instancepb.Instance{}
	return inst, protojson.Unmarshal([]byte(spec), inst)
}

func (a *instanceAdmin) GetInstance(_ context.Context, r *instancepb.GetInstanceRequest) (*instancepb.Instance, error) {
	return a.s.loadInstance(r.GetName())
}

func (a *instanceAdmin) ListInstances(_ context.Context, r *instancepb.ListInstancesRequest) (*instancepb.ListInstancesResponse, error) {
	project := projectOf(r.GetParent())
	if project == "" || r.GetParent() != "projects/"+project {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parent %q: want projects/PROJECT.", r.GetParent())
	}
	filter, err := secretmanager.ParseFilter(r.GetFilter(), instanceFilterSchema)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	db, err := a.s.projectDB(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM spanner_instances ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &instancepb.ListInstancesResponse{}
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		inst := &instancepb.Instance{}
		if err := protojson.Unmarshal([]byte(spec), inst); err != nil {
			return nil, err
		}
		if filter.Match(instanceFields{inst}) {
			res.Instances = append(res.Instances, inst)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.Instances, res.NextPageToken, err = gcplocal.Page(r.GetPageSize(), r.GetPageToken(), res.Instances)
	return res, err
}

// Fields of an instance an update can't change.
var immutableInstanceFields = []string{"name", "state", "create_time", "update_time", "endpoint_uris"}

func (a *instanceAdmin) UpdateInstance(ctx context.Context, r *instancepb.UpdateInstanceRequest) (*longrunningpb.Operation, error) {
	return a.updateInstance(ctx, r, false)
}

func (a *instanceAdmin) updateInstance(ctx context.Context, r *instancepb.UpdateInstanceRequest, move bool) (*longrunningpb.Operation, error) {
	s := a.s
	name := r.GetInstance().GetName()
	project := projectOf(name)
	if project == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid instance name %q.", name)
	}
	if r.GetFieldMask() == nil {
		return nil, status.Error(codes.InvalidArgument, "The field_mask in the request is required.")
	}
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	cur, err := s.loadInstance(name)
	if err != nil {
		return nil, err
	}
	next := proto.Clone(cur).(*instancepb.Instance)
	paths := r.GetFieldMask().GetPaths()
	if err := rest.ApplyMask(next, r.GetInstance(), paths, immutableInstanceFields...); err != nil {
		return nil, err
	}
	if contains(paths, "config") {
		if projectOf(next.Config) != "" && projectOf(next.Config) != project {
			return nil, status.Error(codes.InvalidArgument, "The instance configuration must belong to the same project.")
		}
		if _, err := a.GetInstanceConfig(ctx, &instancepb.GetInstanceConfigRequest{Name: next.Config}); err != nil {
			return nil, err
		}
	}
	// The emulator reports both nodes and processing units.
	switch {
	case contains(paths, "node_count") && !contains(paths, "processing_units"):
		next.ProcessingUnits = next.NodeCount * 1000
	case contains(paths, "processing_units"):
		next.NodeCount = 0
		if next.ProcessingUnits%1000 == 0 {
			next.NodeCount = next.ProcessingUnits / 1000
		}
	}
	now := timestamppb.New(s.opts.Now())
	next.UpdateTime = now
	spec, err := protojson.Marshal(next)
	if err != nil {
		return nil, err
	}
	db, err := s.projectDB(project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`UPDATE spanner_instances SET spec = ? WHERE name = ?`, string(spec), name); err != nil {
		return nil, err
	}

	if move {
		return s.ops.Complete(name, &instancepb.MoveInstanceResponse{}, &instancepb.MoveInstanceMetadata{
			TargetConfig: next.Config, Progress: &instancepb.OperationProgress{StartTime: now, EndTime: now, ProgressPercent: 100},
		})
	}
	return s.ops.Complete(name, next, &instancepb.UpdateInstanceMetadata{Instance: next, StartTime: now, EndTime: now})

}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (o *operations) GetOperation(ctx context.Context, r *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	if p := strings.Split(r.GetName(), "/"); len(p) == 6 && (p[2] == "instances" || p[2] == "instanceConfigs") {
		if op, err := o.s.ops.GetOperation(ctx, r); status.Code(err) != codes.NotFound {
			return op, err
		}
	}
	return longrunningpb.NewOperationsClient(o.s.conn).GetOperation(ctx, r)
}

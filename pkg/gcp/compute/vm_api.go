package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

type zoneOperations struct {
	computepb.UnimplementedZoneOperationsServer
	s *Service
}

func (x zoneOperations) Get(_ context.Context, r *computepb.GetZoneOperationRequest) (*computepb.Operation, error) {
	return x.s.getOp(r.GetProject(), zoneScope(r.GetZone()), r.GetOperation())
}

func (x zoneOperations) Wait(_ context.Context, r *computepb.WaitZoneOperationRequest) (*computepb.Operation, error) {
	return x.s.getOp(r.GetProject(), zoneScope(r.GetZone()), r.GetOperation())
}

func (s *Service) registerVMs(r *rest.Handler) error {
	services := computepb.File_google_cloud_compute_v1_compute_proto.Services()
	for _, api := range []struct {
		name protoreflect.Name
		impl any
	}{
		{"MachineTypes", machineTypes{}}, {"Images", images{s: s}},
		{"Disks", disks{s: s}}, {"RegionDisks", regionDisks{s: s}}, {"Snapshots", snapshots{s: s}},
		{"Instances", instances{s: s}}, {"ZoneOperations", zoneOperations{s: s}},
		{"InstanceTemplates", templates{s: s}}, {"RegionInstanceTemplates", regionTemplates{s: s}},
		{"InstanceGroupManagers", managers{s: s}}, {"RegionInstanceGroupManagers", regionManagers{s: s}},
		{"InstanceGroups", instanceGroups{s: s}}, {"RegionInstanceGroups", regionInstanceGroups{s: s}},
		{"Autoscalers", autoscalers{s: s}}, {"RegionAutoscalers", regionAutoscalers{s: s}},
	} {
		if err := r.Register(services.ByName(api.name), api.impl); err != nil {
			return err
		}
	}
	return nil
}

package gke

import (
	"context"
	"sort"
	"strings"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *Service) ListOperations(_ context.Context, r *pb.ListOperationsRequest) (*pb.ListOperationsResponse, error) {
	a, err := s.parse(legacy(r.Parent, r.ProjectId, r.Zone, "", ""), 4)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &pb.ListOperationsResponse{}
	if p := s.projects[a.project]; p != nil {
		for _, op := range p.Operations {
			if op.Location == a.location || a.location == "-" {
				out.Operations = append(out.Operations, proto.CloneOf(op))
			}
		}
	}
	sort.Slice(out.Operations, func(i, j int) bool {
		a, b := out.Operations[i], out.Operations[j]
		if a.StartTime == b.StartTime {
			return a.Name < b.Name
		}
		return a.StartTime < b.StartTime
	})
	return out, nil
}

func (s *Service) operationAddress(name, project, zone, id string) (address, string, error) {
	if name == "" {
		name = legacy("", project, zone, "", "") + "/operations/" + id
	}
	parent, id, ok := strings.Cut(name, "/operations/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return address{}, "", status.Errorf(codes.InvalidArgument, "Invalid operation name %q.", name)
	}
	a, err := s.parse(parent, 4)
	return a, id, err
}

func findOperation(p *projectState, a address, id string) (*pb.Operation, error) {
	if p != nil {
		if op := p.Operations[id]; op != nil && (op.Location == a.location || a.location == "-") {
			return op, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Operation %s not found.", id)
}

func (s *Service) GetOperation(_ context.Context, r *pb.GetOperationRequest) (*pb.Operation, error) {
	a, id, err := s.operationAddress(r.Name, r.ProjectId, r.Zone, r.OperationId)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	op, err := findOperation(s.projects[a.project], a, id)
	if err != nil {
		return nil, err
	}
	return proto.CloneOf(op), nil
}

func (s *Service) CancelOperation(_ context.Context, r *pb.CancelOperationRequest) (*emptypb.Empty, error) {
	a, id, err := s.operationAddress(r.Name, r.ProjectId, r.Zone, r.OperationId)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.copyProject(a.project)
	op, err := findOperation(p, a, id)
	if err != nil {
		return nil, err
	}
	if op.OperationType != pb.Operation_UPGRADE_NODES || (op.Status != pb.Operation_PENDING && op.Status != pb.Operation_RUNNING) {
		return nil, status.Error(codes.FailedPrecondition, "This operation cannot be cancelled.")
	}
	for key, c := range p.Clusters {
		if c.Operation == id {
			next := *c
			next.Spec, next.Operation, next.Previous = proto.CloneOf(c.Previous), "", nil
			if op.Status == pb.Operation_RUNNING {
				next.Spec.Status = pb.Cluster_RECONCILING
				next.PendingSince = s.now()
			}
			p.Clusters[key] = &next
			break
		}
	}
	op = proto.CloneOf(op)
	op.Status, op.EndTime = pb.Operation_DONE, timestamp(s.now())
	op.Error = status.New(codes.Canceled, "Operation cancelled.").Proto()
	p.Operations[id] = op
	if err := s.save(a.project, p); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

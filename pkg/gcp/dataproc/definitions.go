package dataproc

import (
	"context"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const policies = "autoscalingPolicies"
const templates = "workflowTemplates"

func (s *Service) writeDefinition(name, kind string, m, previous proto.Message, create bool, prepare func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return err
	}
	err = get(db, kind, name, previous)
	if create {
		if err == nil {
			return status.Errorf(codes.AlreadyExists, "Resource %s already exists.", name)
		}
		if status.Code(err) != codes.NotFound {
			return err
		}
	} else if err != nil {
		return err
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			return err
		}
	}
	return save(db, kind, name, m)
}

func (s *Service) readDefinition(raw, kind string, m proto.Message) error {
	name, err := canonicalName(raw, kind)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return err
	}
	return get(db, kind, name, m)
}

func (s *Service) deleteDefinition(raw, kind string) (*emptypb.Empty, error) {
	name, err := canonicalName(raw, kind)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, remove(db, kind, name)
}

func listDefinitions[T proto.Message](s *Service, raw, kind string, size int32, token string, makeMessage func() T) ([]T, string, error) {
	base, err := parseParent(raw, true)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(base))
	if err != nil {
		return nil, "", err
	}
	items, err := list(db, kind, base, makeMessage, nil)
	if err != nil {
		return nil, "", err
	}
	return page(items, size, token)
}

func (s *Service) CreateAutoscalingPolicy(_ context.Context, r *pb.CreateAutoscalingPolicyRequest) (*pb.AutoscalingPolicy, error) {
	base, err := parseParent(r.GetParent(), false)
	if err != nil {
		return nil, err
	}
	p := proto.CloneOf(r.GetPolicy())
	name, err := resource(base, policies, p.GetId())
	if err != nil {
		return nil, err
	}
	p.Name = name
	return p, s.writeDefinition(name, policies, p, new(pb.AutoscalingPolicy), true, nil)
}

func (s *Service) GetAutoscalingPolicy(_ context.Context, r *pb.GetAutoscalingPolicyRequest) (*pb.AutoscalingPolicy, error) {
	p := new(pb.AutoscalingPolicy)
	return p, s.readDefinition(r.GetName(), policies, p)
}

func (s *Service) UpdateAutoscalingPolicy(_ context.Context, r *pb.UpdateAutoscalingPolicyRequest) (*pb.AutoscalingPolicy, error) {
	p := proto.CloneOf(r.GetPolicy())
	base, id, err := parseName(p.GetName(), policies)
	if err != nil {
		return nil, err
	}
	name, err := resource(base, policies, id)
	if err != nil {
		return nil, err
	}
	if p.Id != "" && p.Id != id {
		return nil, invalid("Autoscaling policy ID cannot be changed.")
	}
	p.Name, p.Id = name, id
	return p, s.writeDefinition(name, policies, p, new(pb.AutoscalingPolicy), false, nil)
}

func (s *Service) DeleteAutoscalingPolicy(_ context.Context, r *pb.DeleteAutoscalingPolicyRequest) (*emptypb.Empty, error) {
	return s.deleteDefinition(r.GetName(), policies)
}

func (s *Service) ListAutoscalingPolicies(_ context.Context, r *pb.ListAutoscalingPoliciesRequest) (*pb.ListAutoscalingPoliciesResponse, error) {
	items, next, err := listDefinitions(s, r.GetParent(), policies, r.GetPageSize(), r.GetPageToken(), func() *pb.AutoscalingPolicy { return new(pb.AutoscalingPolicy) })
	return &pb.ListAutoscalingPoliciesResponse{Policies: items, NextPageToken: next}, err
}

func (s *Service) CreateWorkflowTemplate(_ context.Context, r *pb.CreateWorkflowTemplateRequest) (*pb.WorkflowTemplate, error) {
	base, err := parseParent(r.GetParent(), false)
	if err != nil {
		return nil, err
	}
	t := proto.CloneOf(r.GetTemplate())
	name, err := resource(base, templates, t.GetId())
	if err != nil {
		return nil, err
	}
	t.Name, t.Version, t.CreateTime, t.UpdateTime = name, 1, now(s), nil
	return t, s.writeDefinition(name, templates, t, new(pb.WorkflowTemplate), true, nil)
}

func (s *Service) GetWorkflowTemplate(_ context.Context, r *pb.GetWorkflowTemplateRequest) (*pb.WorkflowTemplate, error) {
	t := new(pb.WorkflowTemplate)
	if err := s.readDefinition(r.GetName(), templates, t); err != nil {
		return nil, err
	}
	if r.GetVersion() != 0 && r.GetVersion() != t.Version {
		return nil, status.Error(codes.NotFound, "Workflow template version was not found.")
	}
	return t, nil
}

func (s *Service) UpdateWorkflowTemplate(_ context.Context, r *pb.UpdateWorkflowTemplateRequest) (*pb.WorkflowTemplate, error) {
	t := proto.CloneOf(r.GetTemplate())
	base, id, err := parseName(t.GetName(), templates)
	if err != nil {
		return nil, err
	}
	name, err := resource(base, templates, id)
	if err != nil {
		return nil, err
	}
	if t.Id != "" && t.Id != id {
		return nil, invalid("Workflow template ID cannot be changed.")
	}
	t.Name, t.Id = name, id
	old := new(pb.WorkflowTemplate)
	return t, s.writeDefinition(name, templates, t, old, false, func() error {
		if t.Version != old.Version {
			return status.Error(codes.Aborted, "Workflow template version does not match.")
		}
		t.Version++
		t.CreateTime, t.UpdateTime = old.CreateTime, now(s)
		return nil
	})
}

func (s *Service) DeleteWorkflowTemplate(_ context.Context, r *pb.DeleteWorkflowTemplateRequest) (*emptypb.Empty, error) {
	name, err := canonicalName(r.GetName(), templates)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return nil, err
	}
	if r.GetVersion() != 0 {
		t := new(pb.WorkflowTemplate)
		if err := get(db, templates, name, t); err != nil {
			return nil, err
		}
		if t.Version != r.GetVersion() {
			return nil, status.Error(codes.Aborted, "Workflow template version does not match.")
		}
	}
	return &emptypb.Empty{}, remove(db, templates, name)
}

func (s *Service) ListWorkflowTemplates(_ context.Context, r *pb.ListWorkflowTemplatesRequest) (*pb.ListWorkflowTemplatesResponse, error) {
	items, next, err := listDefinitions(s, r.GetParent(), templates, r.GetPageSize(), r.GetPageToken(), func() *pb.WorkflowTemplate { return new(pb.WorkflowTemplate) })
	return &pb.ListWorkflowTemplatesResponse{Templates: items, NextPageToken: next}, err
}

func (*Service) InstantiateWorkflowTemplate(context.Context, *pb.InstantiateWorkflowTemplateRequest) (*opb.Operation, error) {
	return nil, status.Error(codes.Unimplemented, "Workflow template execution is not emulated.")
}

func (*Service) InstantiateInlineWorkflowTemplate(context.Context, *pb.InstantiateInlineWorkflowTemplateRequest) (*opb.Operation, error) {
	return nil, status.Error(codes.Unimplemented, "Workflow template execution is not emulated.")
}

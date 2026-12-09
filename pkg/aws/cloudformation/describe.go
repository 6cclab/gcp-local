package cloudformation

import (
	"context"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type stacksResult struct{ Stacks []stackView }
type listResult struct{ StackSummaries []stackView }
type eventsResult struct{ StackEvents []event }
type resourceInput struct{ StackName, LogicalResourceId, PhysicalResourceId string }
type detailResult struct{ StackResourceDetail resourceView }
type resourcesResult struct{ StackResources []resourceView }
type resourceListResult struct{ StackResourceSummaries []resourceView }

func (s *Service) describe(ctx context.Context, in *nameInput) (*stacksResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, err := s.records(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &stacksResult{}
	if in.StackName != "" {
		r := lookup(rs, in.StackName)
		if r == nil {
			return nil, invalid("Stack with id %s does not exist", in.StackName)
		}
		out.Stacks = append(out.Stacks, r.View)
		return out, nil
	}
	for _, r := range rs {
		if r.View.StackStatus != "DELETE_COMPLETE" {
			out.Stacks = append(out.Stacks, r.View)
		}
	}
	return out, nil
}

func (s *Service) list(ctx context.Context, in *listInput) (*listResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, err := s.records(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &listResult{}
	for _, r := range rs {
		if len(in.StackStatusFilter) == 0 || slices.Contains(in.StackStatusFilter, r.View.StackStatus) {
			view := r.View
			view.Parameters, view.Outputs, view.Tags = nil, nil, nil
			view.TemplateDescription, view.Description = view.Description, ""
			out.StackSummaries = append(out.StackSummaries, view)
		}
	}
	return out, nil
}

func (s *Service) events(ctx context.Context, in *nameInput) (*eventsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(protocol.CallerFrom(ctx), in.StackName)
	if err != nil {
		return nil, err
	}
	slices.Reverse(r.Events)
	return &eventsResult{r.Events}, nil
}

func view(r *record, id string, v resource) resourceView {
	when := protocol.At(v.Updated)
	return resourceView{LogicalResourceId: id, PhysicalResourceId: v.State.Ref, ResourceType: v.Kind, ResourceStatus: v.Status,
		LastUpdatedTimestamp: when, Timestamp: when, StackId: r.View.StackId, StackName: r.View.StackName}
}

func (s *Service) describeResource(ctx context.Context, in *resourceInput) (*detailResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(protocol.CallerFrom(ctx), in.StackName)
	if err != nil {
		return nil, err
	}
	v, ok := r.Resources[in.LogicalResourceId]
	if !ok {
		return nil, invalid("Resource %s does not exist in stack %s", in.LogicalResourceId, in.StackName)
	}
	return &detailResult{view(r, in.LogicalResourceId, v)}, nil
}

func (s *Service) describeResources(ctx context.Context, in *resourceInput) (*resourcesResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, err := s.records(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	if in.StackName != "" {
		r := lookup(rs, in.StackName)
		if r == nil {
			return nil, invalid("Stack with id %s does not exist", in.StackName)
		}
		rs = []*record{r}
	}
	out := &resourcesResult{}
	for _, r := range rs {
		for _, id := range template.Keys(r.Resources) {
			v := r.Resources[id]
			if (in.LogicalResourceId == "" || in.LogicalResourceId == id) && (in.PhysicalResourceId == "" || in.PhysicalResourceId == v.State.Ref) {
				out.StackResources = append(out.StackResources, view(r, id, v))
			}
		}
	}
	return out, nil
}

func (s *Service) listResources(ctx context.Context, in *nameInput) (*resourceListResult, error) {
	out, err := s.describeResources(ctx, &resourceInput{StackName: in.StackName})
	if err != nil {
		return nil, err
	}
	return &resourceListResult{out.StackResources}, nil
}

type terminationInput struct {
	StackName                   string
	EnableTerminationProtection bool
}
type policyInput struct{ StackName, StackPolicyBody, StackPolicyURL string }
type policyResult struct{ StackPolicyBody string }
type continueInput struct {
	StackName, ClientRequestToken, RoleARN string
	ResourcesToSkip                        []string
}

func (s *Service) termination(ctx context.Context, in *terminationInput) (*stackID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := protocol.CallerFrom(ctx)
	r, err := s.find(c, in.StackName)
	if err != nil {
		return nil, err
	}
	if r.View.ParentId != "" {
		return nil, invalid("Termination protection can only be updated on the root stack")
	}
	r.View.EnableTerminationProtection = in.EnableTerminationProtection
	return &stackID{r.View.StackId}, s.save(c, r)
}

func (s *Service) setPolicy(ctx context.Context, in *policyInput) (*struct{}, error) {
	c := protocol.CallerFrom(ctx)
	if in.StackPolicyBody == "" && in.StackPolicyURL == "" {
		return nil, invalid("Either StackPolicyBody or StackPolicyURL must be specified")
	}
	body, err := s.policyBody(ctx, in.StackPolicyBody, in.StackPolicyURL)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(c, in.StackName)
	if err != nil {
		return nil, err
	}
	r.Policy = body
	return nil, s.save(c, r)
}

func (s *Service) getPolicy(ctx context.Context, in *nameInput) (*policyResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(protocol.CallerFrom(ctx), in.StackName)
	if err != nil {
		return nil, err
	}
	return &policyResult{r.Policy}, nil
}

func (s *Service) cancelUpdate(ctx context.Context, in *nameInput) (*struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(protocol.CallerFrom(ctx), in.StackName)
	if err != nil {
		return nil, err
	}
	running := s.running[r.View.StackId]
	if r.View.StackStatus != "UPDATE_IN_PROGRESS" || running == nil {
		return nil, invalid("Stack [%s] cannot be canceled from %s", in.StackName, r.View.StackStatus)
	}
	running.cancel()
	return nil, nil
}

func (s *Service) continueRollback(ctx context.Context, in *continueInput) (*struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := protocol.CallerFrom(ctx)
	r, err := s.find(c, in.StackName)
	if err != nil {
		return nil, err
	}
	if r.View.StackStatus != "UPDATE_ROLLBACK_FAILED" {
		return nil, invalid("Stack [%s] cannot continue rollback from %s", in.StackName, r.View.StackStatus)
	}
	return nil, s.enqueue(ctx, r, job{action: "CONTINUE", next: r.Revision, retain: in.ResourcesToSkip, token: in.ClientRequestToken}, "UPDATE_ROLLBACK_IN_PROGRESS", in.RoleARN)
}

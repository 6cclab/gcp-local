package cloudformation

import (
	"context"
	"encoding/json"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type difference struct{ PropertyPath, ExpectedValue, ActualValue, DifferenceType string }

type resourceDrift struct {
	StackId, LogicalResourceId, PhysicalResourceId, ResourceType, StackResourceDriftStatus string
	ExpectedProperties, ActualProperties                                                   string
	PropertyDifferences                                                                    []difference
	Timestamp                                                                              protocol.Time
}

type detectionResult struct{ StackDriftDetectionId string }
type detectionInput struct{ StackDriftDetectionId string }
type detectionStatus struct {
	StackId, StackDriftDetectionId, StackDriftStatus, DetectionStatus string
	DriftedStackResourceCount                                         int
	Timestamp                                                         protocol.Time
}
type resourceDriftResult struct{ StackResourceDrift resourceDrift }
type resourceDriftsResult struct{ StackResourceDrifts []resourceDrift }
type driftInput struct {
	StackName                                           string
	LogicalResourceIds, StackResourceDriftStatusFilters []string
}

func (s *Service) registerDrift() {
	protocol.Register(s.table, "DetectStackDrift", s.detectDrift)
	protocol.Register(s.table, "DetectStackResourceDrift", s.detectResourceDrift)
	protocol.Register(s.table, "DescribeStackResourceDrifts", s.describeDrifts)
	protocol.Register(s.table, "DescribeStackDriftDetectionStatus", s.describeDetection)
}

func (s *Service) drift(ctx context.Context, r *record, id string, v resource) (resourceDrift, error) {
	d := resourceDrift{StackId: r.View.StackId, LogicalResourceId: id, PhysicalResourceId: v.State.Ref, ResourceType: v.Kind, StackResourceDriftStatus: "NOT_CHECKED", Timestamp: protocol.At(s.now())}
	p, ok := s.provider(r, id, v.Kind, r.Revision.Capabilities)
	if !ok || p.Read == nil {
		return d, nil
	}
	actual, err := p.Read(ctx, s.client, v.State, v.Properties)
	if missing(err) {
		d.StackResourceDriftStatus = "DELETED"
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if actual == nil {
		return d, nil
	}
	d.StackResourceDriftStatus = "IN_SYNC"
	expected := providers.Object{}
	compared := providers.Object{}
	for _, key := range template.Keys(v.Properties) {
		a, present := actual[key]
		if !present {
			continue
		}
		value := v.Properties[key]
		expected[key], compared[key] = value, a
		if !same(a, value) && driftString(a) != driftString(value) {
			d.PropertyDifferences = append(d.PropertyDifferences, difference{"/" + key, driftString(value), driftString(a), "NOT_EQUAL"})
			d.StackResourceDriftStatus = "MODIFIED"
		}
	}
	d.ExpectedProperties = driftString(expected)
	d.ActualProperties = driftString(compared)
	return d, nil
}

func driftString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	body, _ := json.Marshal(v)
	return string(body)
}

func (s *Service) detectDrift(ctx context.Context, in *driftInput) (*detectionResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(c, in.StackName)
	if err != nil {
		return nil, err
	}
	if err := s.detectRecordDrift(ctx, c, r, in.LogicalResourceIds); err != nil {
		return nil, err
	}
	return &detectionResult{r.Detection.StackDriftDetectionId}, nil
}

// detectRecordDrift compares the resources of a stack (every one when ids is
// empty) with the local services, and stores the result on the stack. The
// caller holds the service lock.
func (s *Service) detectRecordDrift(ctx context.Context, c protocol.Caller, r *record, ids []string) error {
	if len(ids) == 0 {
		ids = template.Keys(r.Resources)
	}
	r.Drifts = nil
	count := 0
	for _, id := range ids {
		v, ok := r.Resources[id]
		if !ok {
			return invalid("Resource %s does not exist", id)
		}
		d, err := s.drift(ctx, r, id, v)
		if err != nil {
			return err
		}
		if d.StackResourceDriftStatus == "MODIFIED" || d.StackResourceDriftStatus == "DELETED" {
			count++
		}
		r.Drifts = append(r.Drifts, d)
	}
	r.Detection = detectionStatus{StackId: r.View.StackId, StackDriftDetectionId: s.token(), StackDriftStatus: "IN_SYNC", DetectionStatus: "DETECTION_COMPLETE", DriftedStackResourceCount: count, Timestamp: protocol.At(s.now())}
	if count > 0 {
		r.Detection.StackDriftStatus = "DRIFTED"
	}
	r.View.DriftInformation = &stackDriftInformation{StackDriftStatus: r.Detection.StackDriftStatus, LastCheckTimestamp: r.Detection.Timestamp}
	return s.save(c, r)
}

func (s *Service) detectResourceDrift(ctx context.Context, in *resourceInput) (*resourceDriftResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(c, in.StackName)
	if err != nil {
		return nil, err
	}
	v, ok := r.Resources[in.LogicalResourceId]
	if !ok {
		return nil, invalid("Resource %s does not exist", in.LogicalResourceId)
	}
	d, err := s.drift(ctx, r, in.LogicalResourceId, v)
	if err != nil {
		return nil, err
	}
	for i, prev := range r.Drifts {
		if prev.LogicalResourceId == d.LogicalResourceId {
			r.Drifts[i] = d
			return &resourceDriftResult{d}, s.save(c, r)
		}
	}
	r.Drifts = append(r.Drifts, d)
	return &resourceDriftResult{d}, s.save(c, r)
}

func (s *Service) describeDrifts(ctx context.Context, in *driftInput) (*resourceDriftsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(protocol.CallerFrom(ctx), in.StackName)
	if err != nil {
		return nil, err
	}
	filter := map[string]bool{}
	for _, status := range in.StackResourceDriftStatusFilters {
		filter[status] = true
	}
	out := &resourceDriftsResult{}
	for _, d := range r.Drifts {
		if len(filter) == 0 || filter[d.StackResourceDriftStatus] {
			out.StackResourceDrifts = append(out.StackResourceDrifts, d)
		}
	}
	return out, nil
}

func (s *Service) describeDetection(ctx context.Context, in *detectionInput) (*detectionStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, err := s.records(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		if r.Detection.StackDriftDetectionId == in.StackDriftDetectionId {
			return &r.Detection, nil
		}
	}
	return nil, invalid("Detection %s does not exist", in.StackDriftDetectionId)
}

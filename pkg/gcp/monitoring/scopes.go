package monitoring

import (
	"context"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/monitoring/metricsscope/apiv1/metricsscopepb"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const scopePrefix = "locations/global/metricsScopes/"
const kindMonitoredProject = "monitored-project"

func (s *Service) scopeProject(name string) (string, error) {
	id, ok := strings.CutPrefix(name, scopePrefix)
	if ok && !strings.Contains(id, "/") {
		if project, valid := gcplocal.ResolveProject(s.stateDir, id); valid {
			return project, nil
		}
	}
	return "", status.Errorf(codes.InvalidArgument, "Invalid metrics scope %q.", name)
}

func (s *Service) scopeMembersLocked(project string) ([]*pb.MonitoredProject, error) {
	return listLocked(s, project, kindMonitoredProject, "", func() *pb.MonitoredProject { return &pb.MonitoredProject{} })
}

func (s *Service) scopedProjects(project string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	members, err := s.scopeMembersLocked(project)
	projects := []string{project}
	for _, member := range members {
		_, id, _ := strings.Cut(member.Name, "/projects/")
		if source, ok := gcplocal.ResolveProject(s.stateDir, id); ok {
			projects = append(projects, source)
		}
	}
	return projects, err
}

func (s *Service) GetMetricsScope(_ context.Context, r *pb.GetMetricsScopeRequest) (*pb.MetricsScope, error) {
	project, err := s.scopeProject(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	members, err := s.scopeMembersLocked(project)
	return &pb.MetricsScope{Name: scopePrefix + gcplocal.ProjectNumber(project), MonitoredProjects: members}, err
}

func (s *Service) ListMetricsScopesByMonitoredProject(ctx context.Context, r *pb.ListMetricsScopesByMonitoredProjectRequest) (*pb.ListMetricsScopesByMonitoredProjectResponse, error) {
	id, ok := gcplocal.ResolveProject(s.stateDir, strings.TrimPrefix(r.GetMonitoredResourceContainer(), "projects/"))
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "Invalid monitored project.")
	}
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return nil, err
	}
	out := &pb.ListMetricsScopesByMonitoredProjectResponse{}
	for _, project := range projects {
		scope, err := s.GetMetricsScope(ctx, &pb.GetMetricsScopeRequest{Name: scopePrefix + project})
		if err != nil {
			return nil, err
		}
		for _, member := range scope.MonitoredProjects {
			if strings.HasSuffix(member.Name, "/projects/"+gcplocal.ProjectNumber(id)) {
				out.MetricsScopes = append(out.MetricsScopes, scope)
				break
			}
		}
	}
	return out, nil
}

func finishedScopeOperation(project string, result proto.Message) (*longrunningpb.Operation, error) {
	payload, err := anypb.New(result)
	if err != nil {
		return nil, err
	}
	return &longrunningpb.Operation{Name: "operations/" + project + "-" + randomHex(8), Done: true,
		Result: &longrunningpb.Operation_Response{Response: payload}}, nil
}

func (s *Service) CreateMonitoredProject(_ context.Context, r *pb.CreateMonitoredProjectRequest) (*longrunningpb.Operation, error) {
	project, err := s.scopeProject(r.GetParent())
	if err != nil {
		return nil, err
	}
	id := strings.TrimPrefix(r.GetMonitoredProject().GetName(), "projects/")
	if _, tail, ok := strings.Cut(id, "/projects/"); ok {
		id = tail
	}
	id, ok := gcplocal.ResolveProject(s.stateDir, id)
	if !ok || id == project {
		return nil, status.Error(codes.InvalidArgument, "A monitored project must name a different project.")
	}
	member := &pb.MonitoredProject{Name: scopePrefix + gcplocal.ProjectNumber(project) + "/projects/" + gcplocal.ProjectNumber(id), CreateTime: timestamppb.New(s.opts.Now())}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db(id); err != nil {
		return nil, err
	}
	exists, err := s.getLocked(project, kindMonitoredProject, id, &pb.MonitoredProject{})
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, status.Errorf(codes.AlreadyExists, "%s already exists.", member.Name)
	}
	if err := s.putLocked(project, kindMonitoredProject, id, member); err != nil {
		return nil, err
	}
	return finishedScopeOperation(project, member)
}

func (s *Service) DeleteMonitoredProject(_ context.Context, r *pb.DeleteMonitoredProjectRequest) (*longrunningpb.Operation, error) {
	scope, id, _ := strings.Cut(r.GetName(), "/projects/")
	project, err := s.scopeProject(scope)
	if err != nil {
		return nil, err
	}
	id, ok := gcplocal.ResolveProject(s.stateDir, id)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "%s was not found.", r.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exists, err := s.getLocked(project, kindMonitoredProject, id, &pb.MonitoredProject{})
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, status.Errorf(codes.NotFound, "%s was not found.", r.GetName())
	}
	if err := s.deleteLocked(project, kindMonitoredProject, id); err != nil {
		return nil, err
	}
	return finishedScopeOperation(project, &emptypb.Empty{})
}

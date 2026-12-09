package compute

import (
	"context"
	"database/sql"
	"strconv"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const sharedVPCMigration = `
CREATE TABLE compute_shared_vpc (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	is_host INTEGER NOT NULL,
	host TEXT NOT NULL
);
`

func sharedVPC(db resourceReader) (isHost bool, host string, err error) {
	err = db.QueryRow(`SELECT is_host, host FROM compute_shared_vpc WHERE id = 1`).Scan(&isHost, &host)
	if err == sql.ErrNoRows {
		err = nil
	}
	return
}

func (s *Service) setSharedVPC(project string, resource *computepb.XpnResourceId, op string, enable bool) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	isHost, host, err := sharedVPC(db)
	if err != nil {
		return nil, err
	}
	target := project
	writeDB := db
	if resource == nil {
		if host != "" {
			return nil, status.Error(codes.FailedPrecondition, "The project is attached to a Shared VPC host project.")
		}
		if !enable {
			resources, err := s.sharedVPCResourcesLocked(project)
			if err != nil {
				return nil, err
			}
			if len(resources) > 0 {
				return nil, status.Error(codes.FailedPrecondition, "Remove the service projects before disabling Shared VPC.")
			}
		}
		isHost = enable
	} else {
		if !isHost {
			return nil, status.Error(codes.FailedPrecondition, "The project is not a Shared VPC host project.")
		}
		var ok bool
		target, ok = gcplocal.ResolveProject(s.stateDir, resource.GetId())
		if !ok || checkProject(target) != nil || target == project || resource.GetType() != "PROJECT" {
			return nil, status.Error(codes.InvalidArgument, "Specify a valid service project.")
		}
		writeDB, err = s.db(target)
		if err != nil {
			return nil, err
		}
		isHost, host, err = sharedVPC(writeDB)
		if err != nil {
			return nil, err
		}
		if isHost || (host != "" && host != project) {
			return nil, status.Error(codes.FailedPrecondition, "The service project already belongs to a Shared VPC.")
		}
		host = ""
		if enable {
			host = project
		}
	}
	_, err = writeDB.Exec(`INSERT INTO compute_shared_vpc (id, is_host, host) VALUES (1, ?, ?) ON CONFLICT (id) DO UPDATE SET is_host = excluded.is_host, host = excluded.host`, isHost, host)
	if err != nil {
		return nil, err
	}
	id, _ := strconv.ParseUint(gcplocal.ProjectNumber(target), 10, 64)
	return s.opLocked(db, project, "", op, linkPrefix+"projects/"+target, id)
}

func (x projects) EnableXpnHost(_ context.Context, r *computepb.EnableXpnHostProjectRequest) (*computepb.Operation, error) {
	return x.s.setSharedVPC(r.GetProject(), nil, "enableXpnHost", true)
}

func (x projects) DisableXpnHost(_ context.Context, r *computepb.DisableXpnHostProjectRequest) (*computepb.Operation, error) {
	return x.s.setSharedVPC(r.GetProject(), nil, "disableXpnHost", false)
}

func (x projects) EnableXpnResource(_ context.Context, r *computepb.EnableXpnResourceProjectRequest) (*computepb.Operation, error) {
	resource := r.GetProjectsEnableXpnResourceRequestResource().GetXpnResource()
	if resource == nil {
		return nil, status.Error(codes.InvalidArgument, "Specify a valid service project.")
	}
	return x.s.setSharedVPC(r.GetProject(), resource, "enableXpnResource", true)
}

func (x projects) DisableXpnResource(_ context.Context, r *computepb.DisableXpnResourceProjectRequest) (*computepb.Operation, error) {
	resource := r.GetProjectsDisableXpnResourceRequestResource().GetXpnResource()
	if resource == nil {
		return nil, status.Error(codes.InvalidArgument, "Specify a valid service project.")
	}
	return x.s.setSharedVPC(r.GetProject(), resource, "disableXpnResource", false)
}

func (x projects) GetXpnHost(ctx context.Context, r *computepb.GetXpnHostProjectRequest) (*computepb.Project, error) {
	x.s.mu.Lock()
	var host string
	db, err := x.s.db(r.GetProject())
	if err == nil {
		_, host, err = sharedVPC(db)
	}
	x.s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if host == "" {
		return nil, status.Errorf(codes.NotFound, "Project %s is not associated with a Shared VPC host project.", r.GetProject())
	}
	return x.Get(ctx, &computepb.GetProjectRequest{Project: host})
}

func (s *Service) sharedVPCResourcesLocked(project string) ([]*computepb.XpnResourceId, error) {
	ids, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return nil, err
	}
	var resources []*computepb.XpnResourceId
	for _, id := range ids {
		if id == project {
			continue
		}
		db, err := s.db(id)
		if err != nil {
			return nil, err
		}
		_, host, err := sharedVPC(db)
		if err != nil {
			return nil, err
		}
		if host == project {
			resources = append(resources, &computepb.XpnResourceId{Id: proto.String(id), Type: proto.String("PROJECT")})
		}
	}
	return resources, nil
}

func (x projects) GetXpnResources(_ context.Context, r *computepb.GetXpnResourcesProjectsRequest) (*computepb.ProjectsGetXpnResources, error) {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	resources, err := x.s.sharedVPCResourcesLocked(r.GetProject())
	return &computepb.ProjectsGetXpnResources{Kind: proto.String("compute#projectsGetXpnResources"), Resources: resources}, err
}

func (x projects) ListXpnHosts(ctx context.Context, _ *computepb.ListXpnHostsProjectsRequest) (*computepb.XpnHostList, error) {
	ids, err := gcplocal.ListProjects(x.s.stateDir)
	if err != nil {
		return nil, err
	}
	out := &computepb.XpnHostList{Kind: proto.String("compute#xpnHostList")}
	for _, id := range ids {
		project, err := x.Get(ctx, &computepb.GetProjectRequest{Project: id})
		if err != nil {
			return nil, err
		}
		if project.GetXpnProjectStatus() == "HOST" {
			out.Items = append(out.Items, project)
		}
	}
	return out, nil
}

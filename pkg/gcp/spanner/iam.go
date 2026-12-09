package spanner

import (
	"context"
	"database/sql"
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// policyDB returns the database that holds a resource's policy, once the
// resource exists in the emulator.
func (s *Service) policyDB(ctx context.Context, resource string) (*sql.DB, error) {
	project := projectOf(resource)
	if project == "" {
		return nil, status.Errorf(codes.InvalidArgument, "%q isn't a Spanner instance or database name.", resource)
	}
	var err error
	if strings.Contains(resource, "/backups/") {
		_, err = s.readBackup(resource, nil)
	} else if strings.Contains(resource, "/databases/") {
		_, err = s.databases.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: resource})
	} else {
		_, err = s.instances.GetInstance(ctx, &instancepb.GetInstanceRequest{Name: resource})
	}
	if err != nil {
		return nil, err
	}
	return s.projectDB(project)
}

func (s *Service) GetIamPolicy(ctx context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	db, err := s.policyDB(ctx, r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	db, err := s.policyDB(ctx, r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	if _, err := s.policyDB(ctx, r.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

func (a *instanceAdmin) GetIamPolicy(ctx context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return a.s.GetIamPolicy(ctx, r)
}

func (a *instanceAdmin) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	return a.s.SetIamPolicy(ctx, r)
}

func (a *instanceAdmin) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	return a.s.TestIamPermissions(ctx, r)
}

func (a *databaseAdmin) GetIamPolicy(ctx context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return a.s.GetIamPolicy(ctx, r)
}

func (a *databaseAdmin) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	return a.s.SetIamPolicy(ctx, r)
}

func (a *databaseAdmin) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	return a.s.TestIamPermissions(ctx, r)
}

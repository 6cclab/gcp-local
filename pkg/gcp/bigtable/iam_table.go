package bigtable

import (
	"context"
	"database/sql"
	"strings"

	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

func (s *Service) tablePolicyDB(ctx context.Context, name string) (*sql.DB, error) {
	var err error
	switch {
	case strings.Contains(name, "/authorizedViews/"):
		err = s.getDefinition(name, "authorizedViews", &pb.AuthorizedView{})
	case strings.Contains(name, "/backups/"):
		_, err = s.readBackup(name, nil)
	case strings.Contains(name, "/tables/"):
		err = s.ensureTable(ctx, name)
	default:
		return nil, status.Error(codes.InvalidArgument, "A table, authorized view or backup name is required.")
	}
	if err != nil {
		return nil, err
	}
	db, _, err := s.resourceDB(name)
	return db, err
}

func (a *tableAdminServer) GetIamPolicy(ctx context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	db, err := a.s.tablePolicyDB(ctx, r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (a *tableAdminServer) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	db, err := a.s.tablePolicyDB(ctx, r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (a *tableAdminServer) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	if _, err := a.s.tablePolicyDB(ctx, r.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

func purgeTableState(db *sql.DB, name string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := gcplocal.DeleteResourceTree(tx, name); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM bt_changes WHERE table_name=?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

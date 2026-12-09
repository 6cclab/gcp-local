package billing

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	pb "cloud.google.com/go/billing/apiv1/billingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func (s *Service) projectID(name string) (string, error) {
	if ref, ok := strings.CutPrefix(name, "projects/"); ok {
		if id, ok := gcplocal.ResolveProject(s.stateDir, ref); ok {
			return id, nil
		}
	}
	return "", status.Errorf(codes.PermissionDenied, "Project %q not found or permission denied.", name)
}

func billingInfo(id, account string) *pb.ProjectBillingInfo {
	return &pb.ProjectBillingInfo{
		Name: "projects/" + id + "/billingInfo", ProjectId: id,
		BillingAccountName: account, BillingEnabled: account != "",
	}
}

func (s *Service) GetProjectBillingInfo(_ context.Context, req *pb.GetProjectBillingInfoRequest) (*pb.ProjectBillingInfo, error) {
	id, err := s.projectID(req.GetName())
	if err != nil {
		return nil, err
	}
	var account string
	err = s.db.QueryRow(`SELECT account FROM billing_projects WHERE project = ?`, id).Scan(&account)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return billingInfo(id, account), nil
}

func (s *Service) UpdateProjectBillingInfo(ctx context.Context, req *pb.UpdateProjectBillingInfoRequest) (*pb.ProjectBillingInfo, error) {
	id, err := s.projectID(req.GetName())
	if err != nil {
		return nil, err
	}
	account := req.GetProjectBillingInfo().GetBillingAccountName()
	if account == "" {
		return billingInfo(id, ""), s.UnlinkProject(id)
	}
	if err := validateAccountName(account); err != nil {
		return nil, err
	}
	// Ensure the project is discoverable by number even if no other API has
	// written project state yet.
	projectDB, err := gcplocal.OpenProjectDB(s.stateDir, id)
	if err != nil {
		return nil, err
	}
	if err := projectDB.Close(); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO billing_accounts(name, display_name) VALUES (?, ?) ON CONFLICT(name) DO NOTHING`,
		account, "Billing account "+strings.TrimPrefix(account, "billingAccounts/"))
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(`INSERT INTO billing_projects(project, account, linked_ns) VALUES (?, ?, ?)
		ON CONFLICT(project) DO UPDATE SET account = excluded.account, linked_ns = excluded.linked_ns
		WHERE billing_projects.account != excluded.account`, id, account, s.options.Now().UnixNano())
	if err != nil {
		return nil, err
	}
	return billingInfo(id, account), tx.Commit()
}

// UnlinkProject removes a project's billing association.
func (s *Service) UnlinkProject(id string) error {
	_, err := s.db.Exec(`DELETE FROM billing_projects WHERE project = ?`, id)
	return err
}

func (s *Service) ListProjectBillingInfo(_ context.Context, req *pb.ListProjectBillingInfoRequest) (*pb.ListProjectBillingInfoResponse, error) {
	account := req.GetName()
	if _, err := readAccount(s.db, account); err != nil {
		return nil, err
	}
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT project FROM billing_projects WHERE account = ? AND project > ?
		ORDER BY project LIMIT ?`, account, req.GetPageToken(), size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListProjectBillingInfoResponse{}
	for rows.Next() {
		if len(out.ProjectBillingInfo) == size {
			out.NextPageToken = out.ProjectBillingInfo[size-1].ProjectId
			break
		}
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, err
		}
		out.ProjectBillingInfo = append(out.ProjectBillingInfo, billingInfo(project, account))
	}
	return out, rows.Err()
}

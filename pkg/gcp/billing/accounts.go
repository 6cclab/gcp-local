package billing

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	pb "cloud.google.com/go/billing/apiv1/billingpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

var accountName = regexp.MustCompile(`^billingAccounts/[0-9A-F]{6}-[0-9A-F]{6}-[0-9A-F]{6}$`)
var organizationName = regexp.MustCompile(`^organizations/[0-9]+$`)

func formatAccountID(id string) string {
	return "billingAccounts/" + strings.ToUpper(id[:6]+"-"+id[6:12]+"-"+id[12:])
}

func validateAccountName(name string) error {
	if !accountName.MatchString(name) {
		return status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	return nil
}

func readAccount(db reader, name string) (*pb.BillingAccount, error) {
	if err := validateAccountName(name); err != nil {
		return nil, err
	}
	account := &pb.BillingAccount{Name: name, Open: true, CurrencyCode: currency}
	err := db.QueryRow(`SELECT display_name, master, parent FROM billing_accounts WHERE name = ?`, name).
		Scan(&account.DisplayName, &account.MasterBillingAccount, &account.Parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "Billing account %s not found.", name)
	}
	return account, err
}

func (s *Service) GetBillingAccount(_ context.Context, req *pb.GetBillingAccountRequest) (*pb.BillingAccount, error) {
	return readAccount(s.db, req.GetName())
}

func (s *Service) ListBillingAccounts(_ context.Context, req *pb.ListBillingAccountsRequest) (*pb.ListBillingAccountsResponse, error) {
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	parent := req.GetParent()
	if parent != "" && !organizationName.MatchString(parent) && !accountName.MatchString(parent) {
		return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	var master string
	if filter := req.GetFilter(); filter != "" {
		field, value, ok := strings.Cut(filter, "=")
		master = strings.TrimSpace(value)
		if !ok || strings.TrimSpace(field) != "master_billing_account" || !accountName.MatchString(master) {
			return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
		}
	}
	rows, err := s.db.Query(`SELECT name, display_name, master, parent FROM billing_accounts
		WHERE name > ? AND (? = '' OR master = ?) AND (? = '' OR parent = ?)
		ORDER BY name LIMIT ?`, req.GetPageToken(), master, master, parent, parent, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListBillingAccountsResponse{}
	for rows.Next() {
		if len(out.BillingAccounts) == size {
			out.NextPageToken = out.BillingAccounts[size-1].Name
			break
		}
		account := &pb.BillingAccount{Open: true, CurrencyCode: currency}
		if err := rows.Scan(&account.Name, &account.DisplayName, &account.MasterBillingAccount, &account.Parent); err != nil {
			return nil, err
		}
		out.BillingAccounts = append(out.BillingAccounts, account)
	}
	return out, rows.Err()
}

func (s *Service) CreateBillingAccount(_ context.Context, req *pb.CreateBillingAccountRequest) (*pb.BillingAccount, error) {
	in := req.GetBillingAccount()
	parent := req.GetParent()
	if parent == "" {
		parent = in.GetMasterBillingAccount()
	}
	if _, err := readAccount(s.db, parent); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.GetDisplayName()) == "" || (in.GetMasterBillingAccount() != "" && in.GetMasterBillingAccount() != parent) {
		return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	name, err := s.newAccountName()
	if err != nil {
		return nil, err
	}
	_, err = s.db.Exec(`INSERT INTO billing_accounts(name, display_name, master, parent) VALUES (?, ?, ?, ?)`,
		name, in.GetDisplayName(), parent, parent)
	if err != nil {
		return nil, err
	}
	return readAccount(s.db, name)
}

func (s *Service) UpdateBillingAccount(_ context.Context, req *pb.UpdateBillingAccountRequest) (*pb.BillingAccount, error) {
	for _, path := range req.GetUpdateMask().GetPaths() {
		if path != "display_name" {
			return nil, status.Error(codes.InvalidArgument, "Only display_name can be updated.")
		}
	}
	name := req.GetName()
	if err := validateAccountName(name); err != nil {
		return nil, err
	}
	display := req.GetAccount().GetDisplayName()
	if strings.TrimSpace(display) == "" {
		return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	return scanAccountUpdate(s.db.QueryRow(`UPDATE billing_accounts SET display_name = ? WHERE name = ?
		RETURNING name, display_name, master, parent`, display, name), name)
}

func (s *Service) MoveBillingAccount(_ context.Context, req *pb.MoveBillingAccountRequest) (*pb.BillingAccount, error) {
	name, parent := req.GetName(), req.GetDestinationParent()
	if err := validateAccountName(name); err != nil {
		return nil, err
	}
	if !organizationName.MatchString(parent) {
		return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	account, err := readAccount(tx, name)
	if err != nil {
		return nil, err
	}
	if account.MasterBillingAccount != "" {
		return nil, status.Error(codes.InvalidArgument, "A subaccount cannot be moved.")
	}
	_, err = tx.Exec(`UPDATE billing_accounts SET parent = ? WHERE name = ?`, parent, name)
	if err != nil {
		return nil, err
	}
	account.Parent = parent
	return account, tx.Commit()
}

func scanAccountUpdate(row *sql.Row, name string) (*pb.BillingAccount, error) {
	account := &pb.BillingAccount{Open: true, CurrencyCode: currency}
	err := row.Scan(&account.Name, &account.DisplayName, &account.MasterBillingAccount, &account.Parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "Billing account %s not found.", name)
	}
	return account, err
}

func (s *Service) GetIamPolicy(_ context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	if _, err := readAccount(s.db, req.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Get(s.db, req.GetResource(), nil)
}

func (s *Service) SetIamPolicy(_ context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	if _, err := readAccount(s.db, req.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Set(s.db, req.GetResource(), req.GetPolicy(), req.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	if err := validateAccountName(req.GetResource()); err != nil {
		return nil, err
	}
	// Terraform checks permissions before linking, when the account may not
	// exist yet. The check does not create the account.
	return iampolicy.Test(ctx, req.GetResource(), req.GetPermissions()), nil
}

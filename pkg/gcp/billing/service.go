// Package billing emulates Cloud Billing, the Billing Catalog and Billing Budgets.
package billing

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	pb "cloud.google.com/go/billing/apiv1/billingpb"
	budgetpb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const (
	DefaultAccount = "billingAccounts/000000-000000-000000"
	currency       = "USD"
)

const schema = `
CREATE TABLE billing_accounts (
	name TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	master TEXT NOT NULL DEFAULT '',
	parent TEXT NOT NULL DEFAULT ''
);
INSERT INTO billing_accounts(name, display_name)
VALUES ('billingAccounts/000000-000000-000000', 'gcp-local billing account');
CREATE TABLE billing_projects (
	project TEXT PRIMARY KEY,
	account TEXT NOT NULL REFERENCES billing_accounts(name)
);
CREATE INDEX billing_projects_account ON billing_projects(account, project);
CREATE TABLE billing_budgets (
	name TEXT PRIMARY KEY,
	account TEXT NOT NULL REFERENCES billing_accounts(name),
	spec BLOB NOT NULL
);
CREATE INDEX billing_budgets_account ON billing_budgets(account, name);
`

type Service struct {
	pb.UnimplementedCloudBillingServer
	pb.UnimplementedCloudCatalogServer
	budgetpb.UnimplementedBudgetServiceServer
	stateDir string
	db       *sql.DB
	random   io.Reader
	options  Options
	tickMu   sync.Mutex
	sampled  time.Time
	started  time.Time
}

// Open opens the state shared by all billing accounts and their projects.
func Open(stateDir string) (*Service, error) {
	return OpenWithOptions(stateDir, Options{})
}

// OpenWithOptions opens billing with a service clock and usage integrations.
func OpenWithOptions(stateDir string, options Options) (*Service, error) {
	if options.Now == nil {
		options.Now = time.Now
	}
	db, err := local.OpenDB(filepath.Join(stateDir, "billing"))
	if err != nil {
		return nil, err
	}
	if err = local.Migrate(db, "billing", []string{schema, usageSchema}); err == nil {
		err = iampolicy.Migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	now := options.Now().UTC()
	return &Service{stateDir: stateDir, db: db, random: rand.Reader, options: options, sampled: now, started: now}, nil
}

func (s *Service) Close() error { return s.db.Close() }

func (s *Service) Handler() (http.Handler, error) {
	h := &rest.Handler{MarshalOptions: protojson.MarshalOptions{EmitDefaultValues: true}, DecodeBody: decodeBillingJSON, EncodeBody: encodeBillingJSON}
	for _, service := range []protoreflect.ServiceDescriptor{
		pb.File_google_cloud_billing_v1_cloud_billing_proto.Services().ByName("CloudBilling"),
		pb.File_google_cloud_billing_v1_cloud_catalog_proto.Services().ByName("CloudCatalog"),
		budgetpb.File_google_cloud_billing_budgets_v1_budget_service_proto.Services().ByName("BudgetService"),
	} {
		if err := h.Register(service, s); err != nil {
			return nil, err
		}
	}
	return h, nil
}

type reader interface {
	QueryRow(string, ...any) *sql.Row
}

func pageSize(size int32) (int, error) {
	if size < 0 {
		return 0, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	if size == 0 {
		size = 100
	}
	return int(min(size, 100)), nil
}

func (s *Service) newAccountName() (string, error) {
	var id [9]byte
	if _, err := io.ReadFull(s.random, id[:]); err != nil {
		return "", err
	}
	return formatAccountID(hex.EncodeToString(id[:])), nil
}

// Package iam emulates the IAM API's service accounts: accounts, their keys
// and the IAM policies on them. One implementation of the google.iam.admin.v1
// IAM gRPC service answers both gRPC and REST (Terraform), on one port.
package iam

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"math/big"
	"net/http"
	"sync"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const serviceName = "iam"

// migrations is the IAM schema. Append new steps; never edit old ones. Specs
// are the API resources as protojson. Private keys aren't stored: they're
// returned once, when the key is created, as in IAM.
var migrations = []string{`
CREATE TABLE iam_service_accounts (
	email     TEXT PRIMARY KEY,
	unique_id TEXT NOT NULL UNIQUE,
	spec      TEXT NOT NULL
);
CREATE TABLE iam_service_account_keys (
	name    TEXT PRIMARY KEY,
	account TEXT NOT NULL,
	spec    TEXT NOT NULL
);
`, roleSchema, denySchema, managedSchema, federationSchema}

// Service is the IAM emulator.
type Service struct {
	adminpb.UnimplementedIAMServer

	stateDir string
	now      func() time.Time
	tokenURL string                 // key files' token_uri; empty is Google's
	idTokens delivery.IDTokenSource // signs generateIdToken tokens; nil sends unsigned ones

	awsEndpoint string       // aws-local's address, for AWS federation; empty refuses it
	httpClient  *http.Client // fetches OIDC issuers' keys; nil is a 10 second client

	mu  sync.Mutex
	dbs map[string]*sql.DB

	// hierarchy holds the deny policies of folders and the organization.
	hierarchy      HierarchyScopes
	hierarchyReady bool // the hierarchy database has this service's tables
}

// Open starts the service on stateDir. now is the clock; nil means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	return &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}, nil
}

// Close closes the databases.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API on one port: gRPC and REST under /v1/. The HTTP
// server must accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := rest.NewGRPCServer()
	adminpb.RegisterIAMServer(g, s)
	r := &rest.Handler{}
	if err := r.Register(adminpb.File_google_iam_admin_v1_iam_proto.Services().ByName("IAM"), s); err != nil {
		return nil, err
	}
	if err := s.registerDeny(g, r); err != nil {
		return nil, err
	}
	mux := rest.Mux(g, r)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if s.serveFederation(w, req) {
			return
		}
		mux.ServeHTTP(w, req)
	}), nil
}

// db returns a project's database, opening and migrating it on first use.
// Callers hold s.mu.
func (s *Service) db(project string) (*sql.DB, error) {
	if project == gcplocal.HierarchyProject {
		// The operations of folder and organization deny policies.
		return s.hierarchyDB()
	}
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, serviceName, migrations); err != nil {
		db.Close()
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

func accountNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Service account %s does not exist.", name)
}

func etag(m proto.Message) []byte {
	c := proto.Clone(m)
	c.ProtoReflect().Clear(c.ProtoReflect().Descriptor().Fields().ByName("etag"))
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return sum[:8]
}

// findAccount looks a service account up by email or unique ID, in the
// named project or (for "-", or an email naming its project) wherever it is.
// Callers hold s.mu.
func (s *Service) findAccount(name string) (*sql.DB, *adminpb.ServiceAccount, error) {
	ref, err := parseAccountName(name)
	if err != nil {
		return nil, nil, err
	}
	var projects []string
	switch {
	case ref.Email != "" && emailProject(ref.Email) != "":
		projects = []string{emailProject(ref.Email)}
	case ref.Project != "-":
		projects = []string{ref.Project}
	default:
		if projects, err = gcplocal.ListProjects(s.stateDir); err != nil {
			return nil, nil, err
		}
	}
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			return nil, nil, err
		}
		var spec string
		err = db.QueryRow(`SELECT spec FROM iam_service_accounts WHERE email = ? OR unique_id = ?`, ref.Email, ref.ID).Scan(&spec)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		var sa adminpb.ServiceAccount
		if err := protojson.Unmarshal([]byte(spec), &sa); err != nil {
			return nil, nil, err
		}
		return db, &sa, nil
	}
	if ref.Email != "" {
		// Google's default accounts exist in every project: made on first use.
		if project, display, ok := defaultAccount(ref.Email, func(n string) (string, bool) { return gcplocal.ResolveProject(s.stateDir, n) }); ok {
			return s.createDefaultLocked(project, ref.Email, display)
		}
	}
	return nil, nil, accountNotFound(name)
}

// createDefaultLocked stores one of Google's default service accounts.
func (s *Service) createDefaultLocked(project, email, displayName string) (*sql.DB, *adminpb.ServiceAccount, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, nil, err
	}
	id, err := uniqueID()
	if err != nil {
		return nil, nil, err
	}
	sa := &adminpb.ServiceAccount{
		Name: "projects/" + project + "/serviceAccounts/" + email, ProjectId: project, UniqueId: id,
		Email: email, DisplayName: displayName, Oauth2ClientId: id,
	}
	sa.Etag = etag(sa)
	data, err := protojson.Marshal(sa)
	if err != nil {
		return nil, nil, err
	}
	if _, err := db.Exec(`INSERT INTO iam_service_accounts (email, unique_id, spec) VALUES (?, ?, ?)`, email, id, string(data)); err != nil {
		return nil, nil, err
	}
	return db, sa, nil
}

func saveAccount(db *sql.DB, sa *adminpb.ServiceAccount) error {
	sa.Etag = etag(sa)
	data, err := protojson.Marshal(sa)
	if err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE iam_service_accounts SET spec = ? WHERE email = ?`, string(data), sa.Email)
	return err
}

// ---- Service accounts ----

func (s *Service) CreateServiceAccount(_ context.Context, r *adminpb.CreateServiceAccountRequest) (*adminpb.ServiceAccount, error) {
	project, ok := cutProject(r.GetName())
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid project %q: use projects/PROJECT_ID.", r.GetName())
	}
	if !accountIDPattern.MatchString(r.GetAccountId()) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid account ID %q: use 6 to 30 lowercase letters, digits and hyphens, starting with a letter.", r.GetAccountId())
	}
	in := r.GetServiceAccount()
	if len(in.GetDisplayName()) > 100 || len(in.GetDescription()) > 256 {
		return nil, status.Error(codes.InvalidArgument, "The display name can be at most 100 characters and the description at most 256.")
	}
	email := accountEmail(r.GetAccountId(), project)
	id, err := uniqueID()
	if err != nil {
		return nil, err
	}
	sa := &adminpb.ServiceAccount{
		Name:           "projects/" + project + "/serviceAccounts/" + email,
		ProjectId:      project,
		UniqueId:       id,
		Email:          email,
		DisplayName:    in.GetDisplayName(),
		Description:    in.GetDescription(),
		Oauth2ClientId: id,
	}
	sa.Etag = etag(sa)
	data, err := protojson.Marshal(sa)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`INSERT INTO iam_service_accounts (email, unique_id, spec) VALUES (?, ?, ?) ON CONFLICT (email) DO NOTHING`, email, id, string(data))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Service account %s already exists within project projects/%s.", r.GetAccountId(), project)
	}
	return sa, nil
}

func cutProject(name string) (string, bool) {
	if len(name) <= len("projects/") || name[:len("projects/")] != "projects/" {
		return "", false
	}
	p := name[len("projects/"):]
	return p, gcplocal.ValidateProjectID(p) == nil
}

// uniqueID is a 21-digit numeric ID, the shape IAM gives service accounts.
func uniqueID() (string, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))
	if err != nil {
		return "", err
	}
	return "1" + leftPad(n.String(), 20), nil
}

func leftPad(s string, n int) string {
	for len(s) < n {
		s = "0" + s
	}
	return s
}

func (s *Service) GetServiceAccount(_ context.Context, r *adminpb.GetServiceAccountRequest) (*adminpb.ServiceAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, sa, err := s.findAccount(r.GetName())
	return sa, err
}

func (s *Service) ListServiceAccounts(_ context.Context, r *adminpb.ListServiceAccountsRequest) (*adminpb.ListServiceAccountsResponse, error) {
	project, ok := cutProject(r.GetName())
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid project %q: use projects/PROJECT_ID.", r.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	size := r.GetPageSize()
	if size <= 0 || size > 100 {
		size = 100
	}
	rows, err := db.Query(`SELECT email, spec FROM iam_service_accounts WHERE email > ? ORDER BY email LIMIT ?`, r.GetPageToken(), size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &adminpb.ListServiceAccountsResponse{}
	var last string
	for rows.Next() {
		var email, spec string
		if err := rows.Scan(&email, &spec); err != nil {
			return nil, err
		}
		if int32(len(res.Accounts)) == size {
			res.NextPageToken = last
			break
		}
		var sa adminpb.ServiceAccount
		if err := protojson.Unmarshal([]byte(spec), &sa); err != nil {
			return nil, err
		}
		res.Accounts = append(res.Accounts, &sa)
		last = email
	}
	return res, rows.Err()
}

// UpdateServiceAccount is the older full update: only the display name and
// description change.
func (s *Service) UpdateServiceAccount(_ context.Context, in *adminpb.ServiceAccount) (*adminpb.ServiceAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(in.GetName())
	if err != nil {
		return nil, err
	}
	if len(in.Etag) > 0 && string(in.Etag) != string(sa.Etag) {
		return nil, status.Error(codes.Aborted, "The service account changed since it was read (etag mismatch). Read it again and retry.")
	}
	sa.DisplayName, sa.Description = in.DisplayName, in.Description
	return sa, saveAccount(db, sa)
}

func (s *Service) PatchServiceAccount(_ context.Context, r *adminpb.PatchServiceAccountRequest) (*adminpb.ServiceAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetServiceAccount().GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	for _, p := range paths {
		if p != "display_name" && p != "description" && p != "displayName" {
			return nil, status.Errorf(codes.InvalidArgument, "Field %s can't be updated: only display_name and description can.", p)
		}
	}
	for i, p := range paths {
		if p == "displayName" {
			paths[i] = "display_name"
		}
	}
	if err := rest.ApplyMask(sa, r.GetServiceAccount(), paths); err != nil {
		return nil, err
	}
	return sa, saveAccount(db, sa)
}

func (s *Service) DeleteServiceAccount(_ context.Context, r *adminpb.DeleteServiceAccountRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetName())
	if err != nil {
		return nil, err
	}
	data, err := protojson.Marshal(sa)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// The account stays recoverable for undeleteWindow, as in IAM: its keys
	// and policy don't.
	if _, err := tx.Exec(`INSERT OR REPLACE INTO iam_deleted_accounts (unique_id, email, spec, deleted_at) VALUES (?, ?, ?, ?)`,
		sa.UniqueId, sa.Email, string(data), s.now().Unix()); err != nil {
		return nil, err
	}
	for _, q := range []string{
		`DELETE FROM iam_service_accounts WHERE email = ?`,
		`DELETE FROM iam_service_account_keys WHERE account = ?`,
		`DELETE FROM iam_system_keys WHERE account = ?`,
		`DELETE FROM iam_policies WHERE resource = ?`,
	} {
		if _, err := tx.Exec(q, sa.Email); err != nil {
			return nil, err
		}
	}
	return &emptypb.Empty{}, tx.Commit()
}

func (s *Service) setDisabled(name string, disabled bool) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(name)
	if err != nil {
		return nil, err
	}
	sa.Disabled = disabled
	return &emptypb.Empty{}, saveAccount(db, sa)
}

func (s *Service) EnableServiceAccount(_ context.Context, r *adminpb.EnableServiceAccountRequest) (*emptypb.Empty, error) {
	return s.setDisabled(r.GetName(), false)
}

func (s *Service) DisableServiceAccount(_ context.Context, r *adminpb.DisableServiceAccountRequest) (*emptypb.Empty, error) {
	return s.setDisabled(r.GetName(), true)
}

// ---- IAM policies on service accounts ----
// Keyed by email, so a lookup by unique ID finds the same policy.

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, sa.Email, nil)
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, sa.Email, r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, _, err := s.findAccount(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

// SetIDTokens makes generateIdToken sign its tokens with src (gcp-local's
// OIDC signer), so services that verify them accept them.
func (s *Service) SetIDTokens(src delivery.IDTokenSource) { s.idTokens = src }

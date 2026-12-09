package iam

import (
	"context"
	"database/sql"
	"encoding/hex"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"net/url"
	"regexp"
	"strings"

	"cloud.google.com/go/iam/apiv2/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/google/uuid"
	annotations "google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const denyOperations = "iam_deny_operations"

var denySchema = `
CREATE TABLE iam_deny_policies (id TEXT PRIMARY KEY, spec BLOB NOT NULL);
` + lro.Schema(denyOperations)

type denyAPI struct {
	iampb.UnimplementedPoliciesServer
	*lro.Store
	*Service
}

func (s *Service) registerDeny(g *grpc.Server, r *rest.Handler) error {
	api := &denyAPI{Service: s, Store: &lro.Store{Table: denyOperations, Lock: &s.mu, DB: s.db}}
	iampb.RegisterPoliciesServer(g, api)
	longrunningpb.RegisterOperationsServer(g, api.Store)
	if err := r.Register(iampb.File_google_iam_v2_policy_proto.Services().ByName("Policies"), api); err != nil {
		return err
	}
	get := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods().ByName("GetOperation")
	return r.AddRule(get, &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=projects/*/locations/*/operations/*}"}}, api.Store)
}

const denyAttachment = "cloudresourcemanager.googleapis.com/projects/"

var (
	policyID       = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	denyPermission = regexp.MustCompile(`^[a-z0-9-]+\.googleapis\.com/(?:\*|[a-zA-Z0-9_]+\.(?:\*|[a-zA-Z0-9_]+))$`)
)

// denyScope is where a deny policy is attached and kept. A project's
// policies are in the project's database. A folder's or the organization's
// are in the hierarchy database, under ids prefixed with the attachment
// ("folders/123/block-prod"), and their operations are filed under
// gcplocal.HierarchyProject.
type denyScope struct {
	db *sql.DB
	// project is the project the operations are filed under.
	project string
	// point is the attachment as policy names write it, with the project's
	// number: cloudresourcemanager.googleapis.com/projects/123.
	point string
	// prefix starts the id of each of the scope's rows.
	prefix string
}

// HierarchyScopes is where the deny policies of folders and the organization
// are kept: the hierarchy database. Without it they can't be created.
type HierarchyScopes interface {
	// DB returns the hierarchy database.
	DB() (*sql.DB, error)
	// Exists reports whether a folder or the organization exists.
	Exists(name string) bool
}

// SetHierarchy lets deny policies attach to folders and the organization.
func (s *Service) SetHierarchy(h HierarchyScopes) { s.hierarchy = h }

// hierarchyDB returns the hierarchy database with this service's tables.
// Callers hold s.mu.
func (s *Service) hierarchyDB() (*sql.DB, error) {
	if s.hierarchy == nil {
		return nil, status.Error(codes.FailedPrecondition, "Folders and organizations aren't available in this gcp-local.")
	}
	db, err := s.hierarchy.DB()
	if err != nil {
		return nil, err
	}
	if !s.hierarchyReady {
		if err := local.Migrate(db, serviceName, migrations); err != nil {
			return nil, err
		}
		s.hierarchyReady = true
	}
	return db, nil
}

// target accepts the encoded attachment segment used by clients and the
// decoded path received by REST transcoding.
func (s *denyAPI) target(name string, collection bool) (denyScope, string, error) {
	attachment, id, ok := iamcheck.DenyAttachment(name)
	if !ok || (collection && id != "") || (!collection && !policyID.MatchString(id)) {
		return denyScope{}, "", status.Errorf(codes.InvalidArgument, "Invalid deny policy name: %s.", name)
	}
	if project, isProject := strings.CutPrefix(attachment, "projects/"); isProject {
		project, err := s.roleProject("projects/" + project)
		if err != nil {
			return denyScope{}, "", err
		}
		db, err := s.db(project)
		return denyScope{db: db, project: project, point: denyAttachment + gcplocal.ProjectNumber(project)}, id, err
	}
	if s.hierarchy == nil || !s.hierarchy.Exists(attachment) {
		return denyScope{}, "", status.Errorf(codes.NotFound, "%s does not exist.", attachment)
	}
	db, err := s.hierarchyDB()
	return denyScope{db: db, project: gcplocal.HierarchyProject, point: "cloudresourcemanager.googleapis.com/" + attachment, prefix: attachment + "/"}, id, err
}

func validateDeny(policy *iampb.Policy) error {
	if policy == nil {
		return status.Error(codes.InvalidArgument, "A policy is required.")
	}
	for _, r := range policy.Rules {
		rule := r.GetDenyRule()
		if rule == nil || len(rule.DeniedPrincipals) == 0 || len(rule.DeniedPermissions) == 0 {
			return status.Error(codes.InvalidArgument, "A deny rule requires denied principals and permissions.")
		}
		for _, permissions := range [][]string{rule.DeniedPermissions, rule.ExceptionPermissions} {
			for _, p := range permissions {
				if !denyPermission.MatchString(p) {
					return status.Errorf(codes.InvalidArgument, "Invalid deny permission: %s.", p)
				}
			}
		}
		for _, principals := range [][]string{rule.DeniedPrincipals, rule.ExceptionPrincipals} {
			for _, p := range principals {
				if !strings.HasPrefix(p, "principal://") && !strings.HasPrefix(p, "principalSet://") {
					return status.Errorf(codes.InvalidArgument, "Invalid deny principal: %s.", p)
				}
			}
		}
		if condition := rule.DenialCondition; condition != nil {
			if err := iamcondition.Validate(condition.Expression, true); err != nil {
				return status.Errorf(codes.InvalidArgument, "Invalid denial condition: %v", err)
			}
		}
	}
	return nil
}

func denyGet(q interface{ QueryRow(string, ...any) *sql.Row }, id string) (*iampb.Policy, error) {
	var data []byte
	err := q.QueryRow(`SELECT spec FROM iam_deny_policies WHERE id = ?`, id).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Deny policy %s not found.", id)
	}
	if err != nil {
		return nil, err
	}
	p := new(iampb.Policy)
	return p, proto.Unmarshal(data, p)
}

func (s *denyAPI) GetPolicy(_ context.Context, r *iampb.GetPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, id, err := s.target(r.GetName(), false)
	if err != nil {
		return nil, err
	}
	return denyGet(scope.db, scope.prefix+id)
}

func (s *denyAPI) ListPolicies(_ context.Context, r *iampb.ListPoliciesRequest) (*iampb.ListPoliciesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, _, err := s.target(r.GetParent(), true)
	if err != nil {
		return nil, err
	}
	policies, err := readDenies(scope.db, scope.prefix)
	if err != nil {
		return nil, err
	}
	policies, next, err := page(policies, (*iampb.Policy).GetName, r.GetPageSize(), 100, r.GetPageToken())
	return &iampb.ListPoliciesResponse{Policies: policies, NextPageToken: next}, err
}

// readDenies returns the policies whose ids start with prefix.
func readDenies(db *sql.DB, prefix string) ([]*iampb.Policy, error) {
	rows, err := db.Query(`SELECT spec FROM iam_deny_policies WHERE substr(id, 1, length(?)) = ? ORDER BY id`, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var policies []*iampb.Policy
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		p := new(iampb.Policy)
		if err := proto.Unmarshal(data, p); err != nil {
			return nil, err
		}
		policies = append(policies, p)
	}
	return policies, rows.Err()
}

// DenyPolicies returns the deny policies attached to a project (named by its
// ID), or to a folder or the organization (named "folders/1" or
// "organizations/2").
func (s *Service) DenyPolicies(attachment string) ([]*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Contains(attachment, "/") {
		db, err := s.hierarchyDB()
		if err != nil {
			return nil, err
		}
		return readDenies(db, attachment+"/")
	}
	db, err := s.db(attachment)
	if err != nil {
		return nil, err
	}
	return readDenies(db, "")
}

func (s *denyAPI) CreatePolicy(_ context.Context, r *iampb.CreatePolicyRequest) (*longrunningpb.Operation, error) {
	if !policyID.MatchString(r.GetPolicyId()) {
		return nil, status.Error(codes.InvalidArgument, "Invalid deny policy ID.")
	}
	if err := validateDeny(r.GetPolicy()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, _, err := s.target(r.GetParent(), true)
	if err != nil {
		return nil, err
	}
	p := r.GetPolicy()
	p.Name = "policies/" + url.PathEscape(scope.point) + "/denypolicies/" + r.GetPolicyId()
	p.Uid = uuid.NewString()
	p.CreateTime = timestamppb.New(s.now())
	return s.saveDeny(scope, r.GetPolicyId(), p, true)
}

func (s *denyAPI) UpdatePolicy(_ context.Context, r *iampb.UpdatePolicyRequest) (*longrunningpb.Operation, error) {
	p := r.GetPolicy()
	if err := validateDeny(p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, id, err := s.target(p.GetName(), false)
	if err != nil {
		return nil, err
	}
	cur, err := denyGet(scope.db, scope.prefix+id)
	if err != nil {
		return nil, err
	}
	if p.Etag != "" && p.Etag != cur.Etag {
		return nil, status.Error(codes.Aborted, "The policy etag does not match.")
	}
	p.Name, p.Uid, p.CreateTime = cur.Name, cur.Uid, cur.CreateTime
	return s.saveDeny(scope, id, p, false)
}

func (s *denyAPI) saveDeny(scope denyScope, id string, p *iampb.Policy, create bool) (*longrunningpb.Operation, error) {
	db, project, id := scope.db, scope.project, scope.prefix+id
	p.UpdateTime = timestamppb.New(s.now())
	p.Etag = ""
	p.Etag = hex.EncodeToString(etag(p))
	data, err := proto.Marshal(p)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if create {
		res, err := tx.Exec(`INSERT INTO iam_deny_policies (id, spec) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, data)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, status.Errorf(codes.AlreadyExists, "Deny policy %s already exists.", p.Name)
		}
	} else if _, err := tx.Exec(`UPDATE iam_deny_policies SET spec = ? WHERE id = ?`, data, id); err != nil {
		return nil, err
	}
	return s.finishDeny(tx, project, p)
}

func (s *denyAPI) DeletePolicy(_ context.Context, r *iampb.DeletePolicyRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, id, err := s.target(r.GetName(), false)
	if err != nil {
		return nil, err
	}
	db, project, id := scope.db, scope.project, scope.prefix+id
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := denyGet(tx, id)
	if err != nil {
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != p.Etag {
		return nil, status.Error(codes.Aborted, "The policy etag does not match.")
	}
	if _, err := tx.Exec(`DELETE FROM iam_deny_policies WHERE id = ?`, id); err != nil {
		return nil, err
	}
	p.DeleteTime = timestamppb.New(s.now())
	return s.finishDeny(tx, project, p)
}

func (s *denyAPI) finishDeny(tx *sql.Tx, project string, p *iampb.Policy) (*longrunningpb.Operation, error) {
	metadata, err := anypb.New(&iampb.PolicyOperationMetadata{CreateTime: timestamppb.New(s.now())})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{
		Name:     "projects/" + project + "/locations/global/operations/" + uuid.NewString(),
		Metadata: metadata,
	}
	if err := s.FinishLocked(tx, op, p, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

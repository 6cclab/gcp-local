package iam

import (
	"context"
	"database/sql"
	"encoding/hex"
	"gcp-local/pkg/gcp/gcplocal"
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

	"gcp-local/pkg/gcp/iamcheck"
	"gcp-local/pkg/gcp/iamcondition"
	"gcp-local/pkg/gcp/lro"
	"gcp-local/pkg/gcp/rest"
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

// target accepts the encoded attachment segment used by clients and the
// decoded path received by REST transcoding.
func (s *denyAPI) target(name string, collection bool) (*sql.DB, string, string, error) {
	project, id, ok := iamcheck.DenyTarget(name)
	if !ok || (collection && id != "") || (!collection && !policyID.MatchString(id)) {
		return nil, "", "", status.Errorf(codes.InvalidArgument, "Invalid deny policy name: %s.", name)
	}
	project, err := s.roleProject("projects/" + project)
	if err != nil {
		return nil, "", "", err
	}
	db, err := s.db(project)
	return db, project, id, err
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
	db, _, id, err := s.target(r.GetName(), false)
	if err != nil {
		return nil, err
	}
	return denyGet(db, id)
}

func (s *denyAPI) ListPolicies(_ context.Context, r *iampb.ListPoliciesRequest) (*iampb.ListPoliciesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, _, err := s.target(r.GetParent(), true)
	if err != nil {
		return nil, err
	}
	policies, err := readDenies(db)
	if err != nil {
		return nil, err
	}
	policies, next, err := page(policies, (*iampb.Policy).GetName, r.GetPageSize(), 100, r.GetPageToken())
	return &iampb.ListPoliciesResponse{Policies: policies, NextPageToken: next}, err
}

func readDenies(db *sql.DB) ([]*iampb.Policy, error) {
	rows, err := db.Query(`SELECT spec FROM iam_deny_policies ORDER BY id`)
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

func (s *Service) DenyPolicies(project string) ([]*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return readDenies(db)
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
	db, project, _, err := s.target(r.GetParent(), true)
	if err != nil {
		return nil, err
	}
	p := r.GetPolicy()
	p.Name = "policies/" + url.PathEscape(denyAttachment+gcplocal.ProjectNumber(project)) + "/denypolicies/" + r.GetPolicyId()
	p.Uid = uuid.NewString()
	p.CreateTime = timestamppb.New(s.now())
	return s.saveDeny(db, project, r.GetPolicyId(), p, true)
}

func (s *denyAPI) UpdatePolicy(_ context.Context, r *iampb.UpdatePolicyRequest) (*longrunningpb.Operation, error) {
	p := r.GetPolicy()
	if err := validateDeny(p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, project, id, err := s.target(p.GetName(), false)
	if err != nil {
		return nil, err
	}
	cur, err := denyGet(db, id)
	if err != nil {
		return nil, err
	}
	if p.Etag != "" && p.Etag != cur.Etag {
		return nil, status.Error(codes.Aborted, "The policy etag does not match.")
	}
	p.Name, p.Uid, p.CreateTime = cur.Name, cur.Uid, cur.CreateTime
	return s.saveDeny(db, project, id, p, false)
}

func (s *denyAPI) saveDeny(db *sql.DB, project, id string, p *iampb.Policy, create bool) (*longrunningpb.Operation, error) {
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
	db, project, id, err := s.target(r.GetName(), false)
	if err != nil {
		return nil, err
	}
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

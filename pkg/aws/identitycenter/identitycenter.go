// Package identitycenter implements the Identity Center administration and directory APIs.
package identitycenter

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/organizations"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local"
)

const AdminTarget = "SWBExternalService"
const StoreTarget = "AWSIdentityStore"

type Service struct {
	db           *sql.DB
	mu           sync.Mutex
	now          func() time.Time
	org          *organizations.Service
	iam          *iam.Service
	admin, store *protocol.Table
}

func Open(stateDir string, now func() time.Time, org *organizations.Service, roles *iam.Service) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	db, err := local.OpenDB(awslocal.GlobalDir(stateDir))
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "identitycenter", []string{
		`CREATE TABLE identity_center (organization TEXT PRIMARY KEY, document TEXT NOT NULL)`,
	}); err != nil {
		db.Close()
		return nil, err
	}
	s := &Service{db: db, now: now, org: org, iam: roles, admin: protocol.NewTable("sso-admin"), store: protocol.NewTable("identitystore")}
	s.registerDirectory()
	s.registerPermissionSets()
	s.registerAssignments()
	return s, nil
}

func (s *Service) Close() error                { return s.db.Close() }
func (s *Service) AdminTable() *protocol.Table { return s.admin }
func (s *Service) StoreTable() *protocol.Table { return s.store }
func (s *Service) AdminHandler() http.Handler {
	return protocol.JSONHandler(s.admin, AdminTarget, "1.1")
}
func (s *Service) StoreHandler() http.Handler {
	return protocol.JSONHandler(s.store, StoreTarget, "1.1")
}

type fields map[string]any

func (f *fields) AuthorizationFields() map[string]any { return *f }

func str(f fields, key string) string {
	v, _ := f[key].(string)
	return v
}

func obj(f fields, key string) fields {
	v, _ := f[key].(map[string]any)
	return v
}

func array(f fields, key string) []any {
	v, _ := f[key].([]any)
	return v
}

type directory struct {
	CreatedDate                float64
	Region                     string
	Users, Groups, Memberships map[string]fields
	PermissionSets             map[string]*permissionSet
	Assignments                map[string]assignment
	Events                     map[string]fields
}

type instance struct{ arn, store, owner, region string }

func (s *Service) operation(table *protocol.Table, name string, write bool, handler func(context.Context, *directory, instance, fields) (fields, error)) {
	protocol.Register(table, name, func(ctx context.Context, in *fields) (*fields, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		org, owner, allowed, err := s.org.IdentityCenter(ctx)
		if err != nil {
			return nil, err
		}
		if !allowed {
			if org == "" && name == "ListInstances" {
				return &fields{"Instances": []fields{}}, nil
			}
			return nil, fail(403, "AccessDeniedException", "You don't have permissions to access this resource.")
		}
		d, i, err := s.readDirectory(ctx, org, owner)
		if err != nil {
			return nil, err
		}
		if arn := str(*in, "InstanceArn"); arn != "" && arn != i.arn || table == s.store && str(*in, "IdentityStoreId") != i.store {
			return nil, notFound()
		}
		out, err := handler(ctx, d, i, *in)
		if err == nil && write {
			data, encodeErr := json.Marshal(d)
			if encodeErr != nil {
				return nil, encodeErr
			}
			_, err = s.db.ExecContext(ctx, `INSERT INTO identity_center VALUES (?,?) ON CONFLICT(organization) DO UPDATE SET document=excluded.document`, org, data)
		}
		if out == nil {
			out = fields{}
		}
		return &out, err
	})
}

func fail(status int, code, message string) error {
	return protocol.Errorf(status, code, "%s", message)
}
func notFound() error {
	return fail(400, "ResourceNotFoundException", "The specified resource was not found.")
}
func invalid() error {
	return fail(400, "ValidationException", "The request contains an invalid value.")
}
func conflict() error {
	return fail(400, "ConflictException", "The requested resource already exists or is in use.")
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func page[T any](in fields, key string, items []T) (fields, error) {
	start := 0
	if token := str(in, "NextToken"); token != "" {
		index, err := strconv.Atoi(token)
		if err != nil || index < 0 || index > len(items) {
			return nil, invalid()
		}
		start = index
	}
	limit := 100
	if raw, ok := in["MaxResults"].(float64); ok && raw != 0 {
		if raw < 1 || raw > 100 {
			return nil, invalid()
		}
		limit = int(raw)
	}
	end := min(start+limit, len(items))
	out := fields{key: items[start:end]}
	if end < len(items) {
		out["NextToken"] = strconv.Itoa(end)
	}
	return out, nil
}

func (s *Service) readDirectory(ctx context.Context, org, owner string) (*directory, instance, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT document FROM identity_center WHERE organization=?", org).Scan(&raw)
	d := directory{Users: map[string]fields{}, Groups: map[string]fields{}, Memberships: map[string]fields{},
		PermissionSets: map[string]*permissionSet{}, Assignments: map[string]assignment{}, Events: map[string]fields{}}
	switch err {
	case nil:
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return nil, instance{}, err
		}
	case sql.ErrNoRows:
	default:
		return nil, instance{}, err
	}
	if d.Region == "" {
		d.Region = protocol.CallerFrom(ctx).Region
		d.CreatedDate = float64(s.now().UnixMilli()) / 1000
	}
	suffix := strings.TrimPrefix(org, "o-")
	i := instance{"arn:aws:sso:::instance/ssoins-" + fmt.Sprintf("%016s", suffix), "d-" + suffix, owner, d.Region}
	return &d, i, nil
}

// Package iampolicy stores the IAM policies of gcp-local's resources
// (buckets, topics, subscriptions, secrets, service accounts, projects). Each
// service keeps its resources' policies in its project's database through
// this package, so the rules (etags, update masks, validation) are the same
// everywhere. Enforcement is handled by iamcheck when enabled.
package iampolicy

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
	"github.com/6cclab/stackyard/pkg/local"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

var migrations = []string{`
CREATE TABLE iam_policies (
	resource TEXT PRIMARY KEY,
	policy   BLOB NOT NULL -- iampb.Policy, binary protobuf
);
`}

// Migrate creates the policy table in a project database. Every service that
// stores policies calls it when it opens a database; it's safe to call from
// several at once.
func Migrate(db *sql.DB) error {
	return local.Migrate(db, "iampolicy", migrations)
}

// Get returns a resource's policy, or def (an empty policy if nil) when none
// has been set.
func Get(db *sql.DB, resource string, def *iampb.Policy) (*iampb.Policy, error) {
	return get(db, resource, def)
}

type querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func get(q querier, resource string, def *iampb.Policy) (*iampb.Policy, error) {
	var data []byte
	err := q.QueryRow(`SELECT policy FROM iam_policies WHERE resource = ?`, resource).Scan(&data)
	if err == sql.ErrNoRows {
		p := &iampb.Policy{Version: 1}
		if def != nil {
			p = proto.Clone(def).(*iampb.Policy)
		}
		p.Etag = Etag(p)
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	var p iampb.Policy
	if err := proto.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Set replaces a resource's policy, as setIamPolicy does: the fields named by
// mask (bindings and etag when it's empty) come from in. A non-empty etag in
// in must match the current policy's, or the call fails with ABORTED, so
// read-modify-write clients (Terraform's *_iam_member) can't lose updates.
func Set(db *sql.DB, resource string, in *iampb.Policy, mask *fieldmaskpb.FieldMask, def *iampb.Policy) (*iampb.Policy, error) {
	return SetChecked(context.Background(), db, resource, in, mask, def)
}

// SetChecked also verifies the policy snapshot used during authorization.
func SetChecked(ctx context.Context, db *sql.DB, resource string, in *iampb.Policy, mask *fieldmaskpb.FieldMask, def *iampb.Policy) (*iampb.Policy, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "The request has no policy.")
	}
	tx, err := db.Begin() // takes the write lock (_txlock=immediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cur, err := get(tx, resource, def)
	if err != nil {
		return nil, err
	}
	if tag := policyCheck(ctx); len(tag) > 0 && !slices.Equal(tag, cur.Etag) {
		return nil, status.Error(codes.Aborted, "The policy changed since it was read (etag mismatch). Read it again and retry.")
	}
	next, err := Merge(cur, in, mask)
	if err != nil {
		return nil, err
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(next)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO iam_policies (resource, policy) VALUES (?, ?)
		ON CONFLICT (resource) DO UPDATE SET policy = excluded.policy`, resource, data); err != nil {
		return nil, err
	}
	return next, tx.Commit()
}

// Delete removes a resource's policy, when the resource itself is deleted: a
// new resource with the same name starts with no policy.
func Delete(db *sql.DB, resource string) error {
	_, err := db.Exec(`DELETE FROM iam_policies WHERE resource = ?`, resource)
	return err
}

// Tester says which of some permissions the caller holds on a resource.
// With IAM enforced, the guard in front of a service puts one in the
// request's context.
type Tester interface {
	Holds(ctx context.Context, resource string, permissions []string) []string
}

type testerKey struct{}

// WithTester returns a context whose testIamPermissions answers come from t.
func WithTester(ctx context.Context, t Tester) context.Context {
	return context.WithValue(ctx, testerKey{}, t)
}

// Test answers testIamPermissions on resource: every permission asked for,
// unless IAM is enforced, when only the ones the caller holds. Call it
// without holding a lock the Tester may need (it reads policies and
// service accounts).
func Test(ctx context.Context, resource string, permissions []string) *iampb.TestIamPermissionsResponse {
	if t, ok := ctx.Value(testerKey{}).(Tester); ok {
		permissions = t.Holds(ctx, resource, permissions)
	}
	return &iampb.TestIamPermissionsResponse{Permissions: permissions}
}

// ---- Rules ----

// Merge applies a setIamPolicy request to the current policy and returns the
// new one, with a new etag.
func Merge(cur, in *iampb.Policy, mask *fieldmaskpb.FieldMask) (*iampb.Policy, error) {
	if len(in.Etag) > 0 && string(in.Etag) != string(cur.Etag) {
		return nil, status.Error(codes.Aborted, "The policy changed since it was read (etag mismatch). Read it again and retry.")
	}
	paths := mask.GetPaths()
	if len(paths) == 0 {
		paths = []string{"bindings", "etag"}
	}
	next := proto.Clone(cur).(*iampb.Policy)
	for _, p := range paths {
		switch p {
		case "bindings":
			next.Bindings = normalize(in.Bindings)
			next.Version = in.Version
		case "audit_configs", "auditConfigs":
			next.AuditConfigs = in.AuditConfigs
		case "etag", "version":
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Invalid update_mask path %q: use bindings, etag or audit_configs.", p)
		}
	}
	if err := Validate(next); err != nil {
		return nil, err
	}
	if next.Version < 1 {
		next.Version = 1
	}
	next.Etag = nil
	next.Etag = Etag(next)
	return next, nil
}

// normalize drops bindings without members and repeated members, as IAM does.
func normalize(bindings []*iampb.Binding) []*iampb.Binding {
	var out []*iampb.Binding
	for _, b := range bindings {
		if b == nil {
			continue
		}
		b = proto.Clone(b).(*iampb.Binding)
		var members []string
		for _, m := range b.Members {
			if !slices.Contains(members, m) {
				members = append(members, m)
			}
		}
		b.Members = members
		if len(members) > 0 {
			out = append(out, b)
		}
	}
	return out
}

var (
	workloadMemberPattern = regexp.MustCompile(`^serviceAccount:[a-z][a-z0-9-]*\.svc\.id\.goog\[[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?\]$`)
	rolePattern           = regexp.MustCompile(`^(roles/[A-Za-z0-9_.]+|(projects|organizations)/[^/]+/roles/[A-Za-z0-9_.]+)$`)
	memberPattern         = regexp.MustCompile(`^((deleted:)?(user|serviceAccount|group):[^:\s]+@[^:\s]+|domain:[^:\s]+|allUsers|allAuthenticatedUsers|principal(Set)?://\S+|project(Owner|Editor|Viewer):[a-z][a-z0-9-]+)$`)
)

// Validate checks roles, members and conditions the way IAM rejects them.
func Validate(p *iampb.Policy) error {
	for _, b := range p.Bindings {
		if !rolePattern.MatchString(b.Role) {
			return status.Errorf(codes.InvalidArgument, "Invalid role %q: roles look like roles/storage.admin or projects/PROJECT/roles/NAME.", b.Role)
		}
		for _, m := range b.Members {
			if !memberPattern.MatchString(m) && !workloadMemberPattern.MatchString(m) {
				return status.Errorf(codes.InvalidArgument, "Invalid member %q in %s: members look like user:EMAIL, serviceAccount:EMAIL, group:EMAIL, domain:DOMAIN, allUsers or allAuthenticatedUsers.", m, b.Role)
			}
		}
		if b.Condition != nil {
			if p.Version != 3 {
				return status.Error(codes.InvalidArgument, "Policy version 1 cannot contain condition bindings.")
			}
			if strings.TrimSpace(b.Condition.Expression) == "" || b.Condition.Title == "" {
				return status.Errorf(codes.InvalidArgument, "The condition on %s needs a title and an expression.", b.Role)
			}
			if err := iamcondition.Validate(b.Condition.Expression, false); err != nil {
				return status.Errorf(codes.InvalidArgument, "Invalid condition expression: %v", err)
			}
		}
	}
	return nil
}

// Etag is a policy's etag: a hash of its contents, so it changes exactly
// when the policy does. An empty version-1 policy gets "ACAB" in base64, the
// etag gcloud shows for a resource nobody has set a policy on (from memory of
// real responses, not checked against the API here).
func Etag(p *iampb.Policy) []byte {
	c := proto.Clone(p).(*iampb.Policy)
	c.Etag = nil
	if len(c.Bindings) == 0 && len(c.AuditConfigs) == 0 && c.Version <= 1 {
		return []byte{0x00, 0x20, 0x01} // "ACAB" in base64
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("marshal policy: %v", err))
	}
	sum := sha256.Sum256(data)
	return sum[:8]
}

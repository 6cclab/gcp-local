package pubsub

import (
	"context"
	"database/sql"
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// IAM policies on topics and subscriptions (the google.iam.v1.IAMPolicy
// service on Pub/Sub's endpoint). Stored and returned, not enforced.

// policyDB returns the database holding an existing topic's or
// subscription's policy. Callers hold s.mu.
func (s *Service) policyDB(resource string) (*sql.DB, error) {
	parts := strings.Split(resource, "/")
	if len(parts) != 4 || parts[0] != "projects" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid resource name given (name=%s).", resource)
	}
	switch parts[2] {
	case "topics":
		if _, ok := s.topics[resource]; !ok {
			return nil, topicNotFound(resource)
		}
	case "subscriptions":
		if _, ok := s.subs[resource]; !ok {
			return nil, subscriptionNotFound(resource)
		}
	case "schemas":
		if _, ok := s.schemas[resource]; !ok {
			return nil, schemaNotFound(resource)
		}
	case "snapshots":
		if err := s.expireSnapshotsLocked(); err != nil {
			return nil, err
		}
		if _, ok := s.snaps[resource]; !ok {
			return nil, snapshotNotFound(resource)
		}
	default:
		return nil, status.Errorf(codes.Unimplemented, "gcp-local doesn't emulate IAM policies on %s.", parts[2])
	}
	return s.db(parts[1])
}

func (s *Service) deletePolicy(resource string) error {
	db, err := s.db(strings.Split(resource, "/")[1])
	if err != nil {
		return err
	}
	return iampolicy.Delete(db, resource)
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

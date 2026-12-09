package iam

import (
	"context"
	"database/sql"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ManagedRole describes an IAM role maintained by another local AWS service.
type ManagedRole struct {
	Name, Path, Trust, Description, Boundary, Inline string
	Managed                                          []string
	Duration                                         int
}

// ProvisionManagedRole replaces the policies on the service's role atomically.
// It preserves the role ID on retries and when the permission set changes.
func (s *Service) ProvisionManagedRole(ctx context.Context, spec ManagedRole) error {
	if err := checkName("RoleName", spec.Name, 64); err != nil {
		return err
	}
	path, err := checkPath(spec.Path)
	if err != nil {
		return err
	}
	if err := checkDocument(spec.Trust); err != nil {
		return err
	}
	if spec.Inline != "" {
		if err := checkDocument(spec.Inline); err != nil {
			return err
		}
	}
	if err := checkSessionDuration(spec.Duration); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		var rec roleRec
		err := getIn(ctx, tx, kindRole, spec.Name, &rec)
		if err != nil {
			if protocol.AsError(err).Code != "NoSuchEntity" {
				return err
			}
			rec.Role = Role{RoleName: spec.Name, RoleId: awslocal.NewID("AROA"), Path: path,
				Arn: arn(c.Account, "role", path, spec.Name), CreateDate: s.stamp()}
		} else if rec.Role.Path != path || !strings.HasPrefix(path, "/aws-reserved/sso.amazonaws.com/") && rec.Role.AssumeRolePolicyDocument != spec.Trust {
			return protocol.Errorf(409, "EntityAlreadyExists", "Role %s already exists.", spec.Name)
		}
		for _, arn := range append(append([]string{}, spec.Managed...), spec.Boundary) {
			if arn != "" {
				if err := s.checkAttachable(ctx, tx, c, arn); err != nil {
					return err
				}
			}
		}
		rec.Role.AssumeRolePolicyDocument = spec.Trust
		rec.Role.Description = spec.Description
		rec.Role.MaxSessionDuration = spec.Duration
		rec.Role.PermissionsBoundary = boundary(spec.Boundary)
		rec.Attached = spec.Managed
		rec.Inline = nil
		if spec.Inline != "" {
			rec.Inline = inlinePolicies{"SSOPermissionSet": spec.Inline}
		}
		if err != nil {
			return insert(ctx, tx, kindRole, spec.Name, &rec)
		}
		return put(ctx, tx, kindRole, spec.Name, &rec)
	})
}

// RemoveManagedRole deletes the service's role and its provisioned policies.
func (s *Service) RemoveManagedRole(ctx context.Context, name, path string) error {
	return s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
		var rec roleRec
		if err := getIn(ctx, tx, kindRole, name, &rec); err != nil {
			if protocol.AsError(err).Code == "NoSuchEntity" {
				return nil
			}
			return err
		}
		if rec.Role.Path != path {
			return protocol.NotFound("NoSuchEntity", "Role %s was not found.", name)
		}
		rec.Attached, rec.Inline = nil, nil
		if err := put(ctx, tx, kindRole, name, &rec); err != nil {
			return err
		}
		return s.deleteRole(ctx, tx, name)
	})
}

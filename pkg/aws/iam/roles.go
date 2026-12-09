package iam

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// AttachedPermissionsBoundary is a role's or user's permissions boundary.
type AttachedPermissionsBoundary struct {
	PermissionsBoundaryType string `json:"PermissionsBoundaryType"`
	PermissionsBoundaryArn  string `json:"PermissionsBoundaryArn"`
}

// RoleLastUsed is always empty: aws-local doesn't track use.
type RoleLastUsed struct {
	LastUsedDate *protocol.Time `json:"LastUsedDate,omitempty"`
	Region       string         `json:"Region,omitempty"`
}

// Role is IAM's Role shape.
type Role struct {
	Path                     string                       `json:"Path"`
	RoleName                 string                       `json:"RoleName"`
	RoleId                   string                       `json:"RoleId"`
	Arn                      string                       `json:"Arn"`
	CreateDate               protocol.Time                `json:"CreateDate"`
	AssumeRolePolicyDocument string                       `json:"AssumeRolePolicyDocument,omitempty"`
	Description              string                       `json:"Description,omitempty"`
	MaxSessionDuration       int                          `json:"MaxSessionDuration,omitempty"`
	PermissionsBoundary      *AttachedPermissionsBoundary `json:"PermissionsBoundary,omitempty"`
	Tags                     []Tag                        `json:"Tags,omitempty"`
	RoleLastUsed             *RoleLastUsed                `json:"RoleLastUsed,omitempty"`
}

type roleRec struct {
	Role Role `json:"role"` // AssumeRolePolicyDocument as sent, not encoded
	policyHolder
}

// out is the role as the API returns it, with its trust policy encoded.
func (r roleRec) out() Role {
	o := r.Role
	o.AssumeRolePolicyDocument = encodeDoc(o.AssumeRolePolicyDocument)
	o.RoleLastUsed = &RoleLastUsed{}
	return o
}

type createRoleIn struct {
	Path                     string `json:"Path"`
	RoleName                 string `json:"RoleName"`
	AssumeRolePolicyDocument string `json:"AssumeRolePolicyDocument"`
	Description              string `json:"Description"`
	MaxSessionDuration       int    `json:"MaxSessionDuration"`
	PermissionsBoundary      string `json:"PermissionsBoundary"`
	Tags                     []Tag  `json:"Tags"`
}

type roleOut struct {
	Role Role `json:"Role"`
}

type roleNameIn struct {
	RoleName string `json:"RoleName"`
}

type listRolesIn struct {
	PathPrefix string `json:"PathPrefix"`
	pageIn
}

type listRolesOut struct {
	Roles []Role `json:"Roles"`
	pageOut
}

type updateRoleIn struct {
	RoleName           string  `json:"RoleName"`
	Description        *string `json:"Description"`
	MaxSessionDuration int     `json:"MaxSessionDuration"`
}

type updateAssumeRolePolicyIn struct {
	RoleName       string `json:"RoleName"`
	PolicyDocument string `json:"PolicyDocument"`
}

type tagRoleIn struct {
	RoleName string `json:"RoleName"`
	Tags     []Tag  `json:"Tags"`
}

type untagRoleIn struct {
	RoleName string   `json:"RoleName"`
	TagKeys  []string `json:"TagKeys"`
}

type listTagsOut struct {
	Tags []Tag `json:"Tags"`
	pageOut
}

type listRoleTagsIn struct {
	RoleName string `json:"RoleName"`
	pageIn
}

type boundaryIn struct {
	RoleName            string `json:"RoleName"`
	UserName            string `json:"UserName"`
	PermissionsBoundary string `json:"PermissionsBoundary"`
}

type createServiceLinkedRoleIn struct {
	AWSServiceName string `json:"AWSServiceName"`
	Description    string `json:"Description"`
	CustomSuffix   string `json:"CustomSuffix"`
}

type deleteServiceLinkedRoleOut struct {
	DeletionTaskId string `json:"DeletionTaskId"`
}

type deletionStatusIn struct {
	DeletionTaskId string `json:"DeletionTaskId"`
}

type deletionStatusOut struct {
	Status string `json:"Status"`
}

func boundary(arn string) *AttachedPermissionsBoundary {
	if arn == "" {
		return nil
	}
	return &AttachedPermissionsBoundary{PermissionsBoundaryType: "Policy", PermissionsBoundaryArn: arn}
}

func (s *Service) registerRoles() {
	s.registerPrincipalPolicies()
	t := s.table
	protocol.Register(t, "CreateRole", s.createRole)
	protocol.Register(t, "GetRole", func(ctx context.Context, in *roleNameIn) (*roleOut, error) {
		r, _, err := read[roleRec](s, ctx, kindRole, in.RoleName)
		if err != nil {
			return nil, err
		}
		return &roleOut{Role: r.out()}, nil
	})
	protocol.Register(t, "ListRoles", func(ctx context.Context, in *listRolesIn) (*listRolesOut, error) {
		rs, _, err := list[roleRec](s, ctx, kindRole)
		if err != nil {
			return nil, err
		}
		rs = pathPrefixed(rs, in.PathPrefix, func(r roleRec) string { return r.Role.Path })
		roles := make([]Role, len(rs))
		for i, r := range rs {
			roles[i] = r.out()
			roles[i].Tags = nil // ListRoles leaves tags out, as AWS does
		}
		items, po, err := page(roles, in.pageIn)
		return &listRolesOut{Roles: items, pageOut: po}, err
	})
	protocol.Register(t, "UpdateRole", func(ctx context.Context, in *updateRoleIn) (*struct{}, error) {
		return nil, update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) error {
			if in.Description != nil {
				r.Role.Description = *in.Description
			}
			if in.MaxSessionDuration != 0 {
				if err := checkSessionDuration(in.MaxSessionDuration); err != nil {
					return err
				}
				r.Role.MaxSessionDuration = in.MaxSessionDuration
			}
			return nil
		})
	})
	protocol.Register(t, "UpdateRoleDescription", func(ctx context.Context, in *updateRoleIn) (*roleOut, error) {
		var out Role
		err := update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) error {
			if in.Description != nil {
				r.Role.Description = *in.Description
			}
			out = r.out()
			return nil
		})
		return &roleOut{Role: out}, err
	})
	protocol.Register(t, "UpdateAssumeRolePolicy", func(ctx context.Context, in *updateAssumeRolePolicyIn) (*struct{}, error) {
		if err := checkDocument(in.PolicyDocument); err != nil {
			return nil, err
		}
		return nil, update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) error {
			r.Role.AssumeRolePolicyDocument = in.PolicyDocument
			return nil
		})
	})
	protocol.Register(t, "DeleteRole", func(ctx context.Context, in *roleNameIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
			return s.deleteRole(ctx, tx, in.RoleName)
		})
	})
	protocol.Register(t, "TagRole", func(ctx context.Context, in *tagRoleIn) (*struct{}, error) {
		return nil, update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) (err error) {
			r.Role.Tags, err = addTags(r.Role.Tags, in.Tags)
			return err
		})
	})
	protocol.Register(t, "UntagRole", func(ctx context.Context, in *untagRoleIn) (*struct{}, error) {
		return nil, update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) error {
			r.Role.Tags = removeTags(r.Role.Tags, in.TagKeys)
			return nil
		})
	})
	protocol.Register(t, "ListRoleTags", func(ctx context.Context, in *listRoleTagsIn) (*listTagsOut, error) {
		r, _, err := read[roleRec](s, ctx, kindRole, in.RoleName)
		if err != nil {
			return nil, err
		}
		items, po, err := page(r.Role.Tags, in.pageIn)
		return &listTagsOut{Tags: items, pageOut: po}, err
	})
	protocol.Register(t, "PutRolePermissionsBoundary", func(ctx context.Context, in *boundaryIn) (*struct{}, error) {
		return nil, update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) error {
			r.Role.PermissionsBoundary = boundary(in.PermissionsBoundary)
			return nil
		})
	})
	protocol.Register(t, "DeleteRolePermissionsBoundary", func(ctx context.Context, in *boundaryIn) (*struct{}, error) {
		return nil, update(s, ctx, kindRole, in.RoleName, func(r *roleRec, _ *sql.Tx, _ protocol.Caller) error {
			r.Role.PermissionsBoundary = nil
			return nil
		})
	})
	protocol.Register(t, "CreateServiceLinkedRole", func(ctx context.Context, in *createServiceLinkedRoleIn) (*roleOut, error) {
		service, _, _ := strings.Cut(in.AWSServiceName, ".")
		if service == "" {
			return nil, protocol.Invalid("AWSServiceName is required, like elasticloadbalancing.amazonaws.com.")
		}
		name := "AWSServiceRoleFor" + strings.ToUpper(service[:1]) + service[1:]
		if service == "autoscaling" {
			name = "AWSServiceRoleForAutoScaling"
		}
		if in.CustomSuffix != "" {
			name += "_" + in.CustomSuffix
		}
		trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"` + in.AWSServiceName + `"},"Action":"sts:AssumeRole"}]}`
		return s.createRole(ctx, &createRoleIn{Path: "/aws-service-role/" + in.AWSServiceName + "/", RoleName: name,
			AssumeRolePolicyDocument: trust, Description: in.Description})
	})
	protocol.Register(t, "DeleteServiceLinkedRole", func(ctx context.Context, in *roleNameIn) (*deleteServiceLinkedRoleOut, error) {
		err := s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			var r roleRec
			if err := getIn(ctx, tx, kindRole, in.RoleName, &r); err != nil {
				return err
			}
			// Service-linked roles come with the service's policies; they go with the role.
			r.Attached, r.Inline = nil, nil
			if err := put(ctx, tx, kindRole, in.RoleName, &r); err != nil {
				return err
			}
			return s.deleteRole(ctx, tx, in.RoleName)
		})
		if err != nil {
			return nil, err
		}
		c := protocol.CallerFrom(ctx)
		return &deleteServiceLinkedRoleOut{DeletionTaskId: "task/aws-service-role/" + c.Account + "/" + in.RoleName}, nil
	})
	protocol.Register(t, "GetServiceLinkedRoleDeletionStatus", func(context.Context, *deletionStatusIn) (*deletionStatusOut, error) {
		return &deletionStatusOut{Status: "SUCCEEDED"}, nil
	})
}

func checkSessionDuration(d int) error {
	if d < 3600 || d > 43200 {
		return protocol.Invalid("MaxSessionDuration must be between 3600 and 43200 seconds.")
	}
	return nil
}

func (s *Service) createRole(ctx context.Context, in *createRoleIn) (*roleOut, error) {
	if err := checkName("RoleName", in.RoleName, 64); err != nil {
		return nil, err
	}
	path, err := checkPath(in.Path)
	if err != nil {
		return nil, err
	}
	if err := checkDocument(in.AssumeRolePolicyDocument); err != nil {
		return nil, err
	}
	if in.MaxSessionDuration == 0 {
		in.MaxSessionDuration = 3600
	}
	if err := checkSessionDuration(in.MaxSessionDuration); err != nil {
		return nil, err
	}
	tags, err := addTags(nil, in.Tags)
	if err != nil {
		return nil, err
	}
	var rec roleRec
	err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		rec = roleRec{Role: Role{
			Path: path, RoleName: in.RoleName, RoleId: awslocal.NewID("AROA"),
			Arn: arn(c.Account, "role", path, in.RoleName), CreateDate: s.stamp(),
			AssumeRolePolicyDocument: in.AssumeRolePolicyDocument, Description: in.Description,
			MaxSessionDuration: in.MaxSessionDuration, PermissionsBoundary: boundary(in.PermissionsBoundary), Tags: tags,
		}}
		return insert(ctx, tx, kindRole, in.RoleName, &rec)
	})
	if err != nil {
		return nil, err
	}
	return &roleOut{Role: rec.out()}, nil
}

// deleteRole refuses while the role has policies or is in an instance
// profile, as IAM does: Terraform detaches first.
func (s *Service) deleteRole(ctx context.Context, tx *sql.Tx, name string) error {
	var r roleRec
	if err := getIn(ctx, tx, kindRole, name, &r); err != nil {
		return err
	}
	if len(r.Attached) > 0 || len(r.Inline) > 0 {
		return deleteConflict("Cannot delete entity, must detach all policies first.")
	}
	profiles, err := all[profileRec](ctx, tx, kindProfile)
	if err != nil {
		return err
	}
	for _, p := range profiles {
		if slices.ContainsFunc(p.Roles, func(n string) bool { return strings.EqualFold(n, name) }) {
			return deleteConflict("Cannot delete entity, must remove roles from instance profile first.")
		}
	}
	return remove(ctx, tx, kindRole, name)
}

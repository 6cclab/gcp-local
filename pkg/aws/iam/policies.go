package iam

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Policy is IAM's Policy shape (a managed policy).
type Policy struct {
	PolicyName                    string        `json:"PolicyName"`
	PolicyId                      string        `json:"PolicyId"`
	Arn                           string        `json:"Arn"`
	Path                          string        `json:"Path"`
	DefaultVersionId              string        `json:"DefaultVersionId"`
	AttachmentCount               int           `json:"AttachmentCount"`
	PermissionsBoundaryUsageCount int           `json:"PermissionsBoundaryUsageCount"`
	IsAttachable                  bool          `json:"IsAttachable"`
	Description                   string        `json:"Description,omitempty"`
	CreateDate                    protocol.Time `json:"CreateDate"`
	UpdateDate                    protocol.Time `json:"UpdateDate"`
	Tags                          []Tag         `json:"Tags,omitempty"`
}

// PolicyVersion is one version of a managed policy.
type PolicyVersion struct {
	Document         string        `json:"Document,omitempty"`
	VersionId        string        `json:"VersionId"`
	IsDefaultVersion bool          `json:"IsDefaultVersion"`
	CreateDate       protocol.Time `json:"CreateDate"`
}

type policyRec struct {
	Policy      Policy          `json:"policy"`
	Versions    []PolicyVersion `json:"versions"` // documents as sent, not encoded
	NextVersion int             `json:"next_version"`
}

func (p *policyRec) defaultVersion() *PolicyVersion {
	for i := range p.Versions {
		if p.Versions[i].IsDefaultVersion {
			return &p.Versions[i]
		}
	}
	return nil
}

func (p *policyRec) version(id string) (*PolicyVersion, error) {
	for i := range p.Versions {
		if p.Versions[i].VersionId == id {
			return &p.Versions[i], nil
		}
	}
	return nil, protocol.NotFound("NoSuchEntity", "Policy %s version %s does not exist or is not attachable.", p.Policy.Arn, id)
}

type policyArn struct{ account, path, name string }

// parsePolicyArn splits arn:aws:iam::ACCOUNT:policy/PATH/NAME. ACCOUNT is
// "aws" for AWS managed policies.
func parsePolicyArn(a string) (policyArn, bool) {
	parts := strings.SplitN(a, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "iam" {
		return policyArn{}, false
	}
	if parts[4] != "aws" && !awslocal.ValidAccount(parts[4]) {
		return policyArn{}, false
	}
	rest, ok := strings.CutPrefix(parts[5], "policy/")
	if !ok || rest == "" || strings.HasSuffix(rest, "/") {
		return policyArn{}, false
	}
	i := strings.LastIndex(rest, "/")
	return policyArn{account: parts[4], path: "/" + rest[:i+1], name: rest[i+1:]}, true
}

// policyName finds the stored name of a policy in the caller's account.
func policyName(c protocol.Caller, a string) (string, error) {
	p, ok := parsePolicyArn(a)
	if !ok {
		return "", protocol.Invalid("%q isn't a policy ARN.", a)
	}
	if p.account != c.Account {
		return "", protocol.NotFound("NoSuchEntity", "Policy %s does not exist or is not attachable.", a)
	}
	return p.name, nil
}

// awsManaged stands in for an AWS managed policy, which aws-local accepts by
// ARN without holding AWS's catalogue: an empty document at version v1.
func awsManaged(a string, p policyArn) policyRec {
	return policyRec{
		Policy: Policy{PolicyName: p.name, PolicyId: awslocal.StableID("ANPA", a), Arn: a, Path: p.path,
			DefaultVersionId: "v1", IsAttachable: true},
		Versions: []PolicyVersion{{Document: `{"Version":"2012-10-17","Statement":[]}`, VersionId: "v1", IsDefaultVersion: true}},
	}
}

type createPolicyIn struct {
	PolicyName     string `json:"PolicyName"`
	Path           string `json:"Path"`
	PolicyDocument string `json:"PolicyDocument"`
	Description    string `json:"Description"`
	Tags           []Tag  `json:"Tags"`
}

type policyOut struct {
	Policy Policy `json:"Policy"`
}

type policyArnIn struct {
	PolicyArn string `json:"PolicyArn"`
}

type listPoliciesIn struct {
	Scope             string `json:"Scope"`
	OnlyAttached      bool   `json:"OnlyAttached"`
	PathPrefix        string `json:"PathPrefix"`
	PolicyUsageFilter string `json:"PolicyUsageFilter"`
	pageIn
}

type listPoliciesOut struct {
	Policies []Policy `json:"Policies"`
	pageOut
}

type createPolicyVersionIn struct {
	PolicyArn      string `json:"PolicyArn"`
	PolicyDocument string `json:"PolicyDocument"`
	SetAsDefault   bool   `json:"SetAsDefault"`
}

type policyVersionOut struct {
	PolicyVersion PolicyVersion `json:"PolicyVersion"`
}

type policyVersionIn struct {
	PolicyArn string `json:"PolicyArn"`
	VersionId string `json:"VersionId"`
}

type listPolicyVersionsIn struct {
	PolicyArn string `json:"PolicyArn"`
	pageIn
}

type listPolicyVersionsOut struct {
	Versions []PolicyVersion `json:"Versions"`
	pageOut
}

type tagPolicyIn struct {
	PolicyArn string   `json:"PolicyArn"`
	Tags      []Tag    `json:"Tags"`
	TagKeys   []string `json:"TagKeys"`
}

type listPolicyTagsIn struct {
	PolicyArn string `json:"PolicyArn"`
	pageIn
}

type listEntitiesIn struct {
	PolicyArn    string `json:"PolicyArn"`
	EntityFilter string `json:"EntityFilter"`
	PathPrefix   string `json:"PathPrefix"`
	pageIn
}

type policyRole struct {
	RoleName string `json:"RoleName"`
	RoleId   string `json:"RoleId"`
}

type policyUser struct {
	UserName string `json:"UserName"`
	UserId   string `json:"UserId"`
}

type policyGroup struct {
	GroupName string `json:"GroupName"`
	GroupId   string `json:"GroupId"`
}

type listEntitiesOut struct {
	PolicyGroups []policyGroup `json:"PolicyGroups"`
	PolicyUsers  []policyUser  `json:"PolicyUsers"`
	PolicyRoles  []policyRole  `json:"PolicyRoles"`
	pageOut
}

// withCount fills in a policy's attachment count.
func withCount(ctx context.Context, q querier, p Policy) (Policy, error) {
	roles, users, groups, err := holdersOf(ctx, q, p.Arn)
	p.AttachmentCount = len(roles) + len(users) + len(groups)
	return p, err
}

// loadPolicy reads a policy by ARN, from the account or as AWS managed.
func (s *Service) loadPolicy(ctx context.Context, a string) (*policyRec, querier, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, nil, err
	}
	if p, ok := parsePolicyArn(a); ok && p.account == "aws" {
		rec := awsManaged(a, p)
		return &rec, db, nil
	}
	name, err := policyName(c, a)
	if err != nil {
		return nil, nil, err
	}
	var rec policyRec
	if err := getIn(ctx, db, kindPolicy, name, &rec); err != nil {
		return nil, nil, protocol.NotFound("NoSuchEntity", "Policy %s does not exist or is not attachable.", a)
	}
	return &rec, db, nil
}

// updatePolicy changes an account's own policy.
func (s *Service) updatePolicy(ctx context.Context, a string, f func(*policyRec, *sql.Tx) error) error {
	return s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		name, err := policyName(c, a)
		if err != nil {
			return err
		}
		var rec policyRec
		if err := getIn(ctx, tx, kindPolicy, name, &rec); err != nil {
			return protocol.NotFound("NoSuchEntity", "Policy %s does not exist or is not attachable.", a)
		}
		if err := f(&rec, tx); err != nil {
			return err
		}
		return put(ctx, tx, kindPolicy, name, &rec)
	})
}

func (s *Service) registerPolicies() {
	t := s.table
	protocol.Register(t, "CreatePolicy", func(ctx context.Context, in *createPolicyIn) (*policyOut, error) {
		if err := checkName("PolicyName", in.PolicyName, 128); err != nil {
			return nil, err
		}
		path, err := checkPath(in.Path)
		if err != nil {
			return nil, err
		}
		if err := checkDocument(in.PolicyDocument); err != nil {
			return nil, err
		}
		tags, err := addTags(nil, in.Tags)
		if err != nil {
			return nil, err
		}
		var rec policyRec
		err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			now := s.stamp()
			rec = policyRec{
				Policy: Policy{PolicyName: in.PolicyName, PolicyId: awslocal.NewID("ANPA"),
					Arn: arn(c.Account, "policy", path, in.PolicyName), Path: path, DefaultVersionId: "v1",
					IsAttachable: true, Description: in.Description, CreateDate: now, UpdateDate: now, Tags: tags},
				Versions:    []PolicyVersion{{Document: in.PolicyDocument, VersionId: "v1", IsDefaultVersion: true, CreateDate: now}},
				NextVersion: 2,
			}
			return insert(ctx, tx, kindPolicy, in.PolicyName, &rec)
		})
		if err != nil {
			return nil, err
		}
		out := rec.Policy
		out.Description = "" // CreatePolicy's response leaves it out, as AWS's does
		return &policyOut{Policy: out}, nil
	})
	protocol.Register(t, "GetPolicy", func(ctx context.Context, in *policyArnIn) (*policyOut, error) {
		rec, q, err := s.loadPolicy(ctx, in.PolicyArn)
		if err != nil {
			return nil, err
		}
		p, err := withCount(ctx, q, rec.Policy)
		return &policyOut{Policy: p}, err
	})
	protocol.Register(t, "DeletePolicy", func(ctx context.Context, in *policyArnIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			name, err := policyName(c, in.PolicyArn)
			if err != nil {
				return err
			}
			var rec policyRec
			if err := getIn(ctx, tx, kindPolicy, name, &rec); err != nil {
				return protocol.NotFound("NoSuchEntity", "Policy %s does not exist or is not attachable.", in.PolicyArn)
			}
			roles, users, groups, err := holdersOf(ctx, tx, in.PolicyArn)
			if err != nil {
				return err
			}
			if len(roles)+len(users)+len(groups) > 0 {
				return deleteConflict("Cannot delete a policy attached to entities.")
			}
			if len(rec.Versions) > 1 {
				return deleteConflict("This policy has more than one version. Before you delete a policy, you must delete the policy's versions. The default version is deleted with the policy.")
			}
			return remove(ctx, tx, kindPolicy, name)
		})
	})
	protocol.Register(t, "ListPolicies", func(ctx context.Context, in *listPoliciesIn) (*listPoliciesOut, error) {
		var policies []Policy
		if in.Scope != "AWS" {
			recs, c, err := list[policyRec](s, ctx, kindPolicy)
			if err != nil {
				return nil, err
			}
			db, err := s.dbs.For(c.Account)
			if err != nil {
				return nil, err
			}
			recs = pathPrefixed(recs, in.PathPrefix, func(p policyRec) string { return p.Policy.Path })
			for _, r := range recs {
				p, err := withCount(ctx, db, r.Policy)
				if err != nil {
					return nil, err
				}
				if in.OnlyAttached && p.AttachmentCount == 0 {
					continue
				}
				p.Description, p.Tags = "", nil
				policies = append(policies, p)
			}
		}
		items, po, err := page(policies, in.pageIn)
		return &listPoliciesOut{Policies: items, pageOut: po}, err
	})
	protocol.Register(t, "CreatePolicyVersion", func(ctx context.Context, in *createPolicyVersionIn) (*policyVersionOut, error) {
		if err := checkDocument(in.PolicyDocument); err != nil {
			return nil, err
		}
		var v PolicyVersion
		err := s.updatePolicy(ctx, in.PolicyArn, func(rec *policyRec, _ *sql.Tx) error {
			if len(rec.Versions) >= 5 {
				return protocol.Conflict("LimitExceeded", "A managed policy can have up to 5 versions. Before you create a new version, you must delete an existing version.")
			}
			now := s.stamp()
			v = PolicyVersion{Document: in.PolicyDocument, VersionId: "v" + strconv.Itoa(rec.NextVersion), CreateDate: now}
			rec.NextVersion++
			if in.SetAsDefault {
				for i := range rec.Versions {
					rec.Versions[i].IsDefaultVersion = false
				}
				v.IsDefaultVersion = true
				rec.Policy.DefaultVersionId = v.VersionId
			}
			rec.Versions = append(rec.Versions, v)
			rec.Policy.UpdateDate = now
			return nil
		})
		v.Document = ""
		return &policyVersionOut{PolicyVersion: v}, err
	})
	protocol.Register(t, "GetPolicyVersion", func(ctx context.Context, in *policyVersionIn) (*policyVersionOut, error) {
		rec, _, err := s.loadPolicy(ctx, in.PolicyArn)
		if err != nil {
			return nil, err
		}
		v, err := rec.version(in.VersionId)
		if err != nil {
			return nil, err
		}
		out := *v
		out.Document = encodeDoc(out.Document)
		return &policyVersionOut{PolicyVersion: out}, nil
	})
	protocol.Register(t, "ListPolicyVersions", func(ctx context.Context, in *listPolicyVersionsIn) (*listPolicyVersionsOut, error) {
		rec, _, err := s.loadPolicy(ctx, in.PolicyArn)
		if err != nil {
			return nil, err
		}
		versions := make([]PolicyVersion, len(rec.Versions))
		for i, v := range rec.Versions {
			v.Document = ""
			versions[len(versions)-1-i] = v // newest first
		}
		items, po, err := page(versions, in.pageIn)
		return &listPolicyVersionsOut{Versions: items, pageOut: po}, err
	})
	protocol.Register(t, "DeletePolicyVersion", func(ctx context.Context, in *policyVersionIn) (*struct{}, error) {
		return nil, s.updatePolicy(ctx, in.PolicyArn, func(rec *policyRec, _ *sql.Tx) error {
			v, err := rec.version(in.VersionId)
			if err != nil {
				return err
			}
			if v.IsDefaultVersion {
				return deleteConflict("Cannot delete the default version of a policy.")
			}
			rec.Versions = slices.DeleteFunc(rec.Versions, func(x PolicyVersion) bool { return x.VersionId == in.VersionId })
			return nil
		})
	})
	protocol.Register(t, "SetDefaultPolicyVersion", func(ctx context.Context, in *policyVersionIn) (*struct{}, error) {
		return nil, s.updatePolicy(ctx, in.PolicyArn, func(rec *policyRec, _ *sql.Tx) error {
			if _, err := rec.version(in.VersionId); err != nil {
				return err
			}
			for i := range rec.Versions {
				rec.Versions[i].IsDefaultVersion = rec.Versions[i].VersionId == in.VersionId
			}
			rec.Policy.DefaultVersionId = in.VersionId
			rec.Policy.UpdateDate = s.stamp()
			return nil
		})
	})
	protocol.Register(t, "TagPolicy", func(ctx context.Context, in *tagPolicyIn) (*struct{}, error) {
		return nil, s.updatePolicy(ctx, in.PolicyArn, func(rec *policyRec, _ *sql.Tx) (err error) {
			rec.Policy.Tags, err = addTags(rec.Policy.Tags, in.Tags)
			return err
		})
	})
	protocol.Register(t, "UntagPolicy", func(ctx context.Context, in *tagPolicyIn) (*struct{}, error) {
		return nil, s.updatePolicy(ctx, in.PolicyArn, func(rec *policyRec, _ *sql.Tx) error {
			rec.Policy.Tags = removeTags(rec.Policy.Tags, in.TagKeys)
			return nil
		})
	})
	protocol.Register(t, "ListPolicyTags", func(ctx context.Context, in *listPolicyTagsIn) (*listTagsOut, error) {
		rec, _, err := s.loadPolicy(ctx, in.PolicyArn)
		if err != nil {
			return nil, err
		}
		items, po, err := page(rec.Policy.Tags, in.pageIn)
		return &listTagsOut{Tags: items, pageOut: po}, err
	})
	protocol.Register(t, "ListEntitiesForPolicy", func(ctx context.Context, in *listEntitiesIn) (*listEntitiesOut, error) {
		_, q, err := s.loadPolicy(ctx, in.PolicyArn)
		if err != nil {
			return nil, err
		}
		out := &listEntitiesOut{PolicyGroups: []policyGroup{}, PolicyUsers: []policyUser{}, PolicyRoles: []policyRole{}}
		want := func(kind string) bool { return in.EntityFilter == "" || strings.EqualFold(in.EntityFilter, kind) }
		if want("Role") {
			rs, err := all[roleRec](ctx, q, kindRole)
			if err != nil {
				return nil, err
			}
			for _, r := range rs {
				if slices.Contains(r.Attached, in.PolicyArn) {
					out.PolicyRoles = append(out.PolicyRoles, policyRole{RoleName: r.Role.RoleName, RoleId: r.Role.RoleId})
				}
			}
		}
		if want("User") {
			us, err := all[userRec](ctx, q, kindUser)
			if err != nil {
				return nil, err
			}
			for _, u := range us {
				if slices.Contains(u.Attached, in.PolicyArn) {
					out.PolicyUsers = append(out.PolicyUsers, policyUser{UserName: u.User.UserName, UserId: u.User.UserId})
				}
			}
		}
		if want("Group") {
			gs, err := all[groupRec](ctx, q, kindGroup)
			if err != nil {
				return nil, err
			}
			for _, g := range gs {
				if slices.Contains(g.Attached, in.PolicyArn) {
					out.PolicyGroups = append(out.PolicyGroups, policyGroup{GroupName: g.Group.GroupName, GroupId: g.Group.GroupId})
				}
			}
		}
		return out, nil
	})
}

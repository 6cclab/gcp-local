package iam

import (
	"context"
	"database/sql"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
)

type PrincipalPolicies struct {
	ARN, Type, Username string
	Tags                map[string]string
	Policies            policy.Policies
}

func (s *Service) PrincipalPolicies(ctx context.Context, arn string) (PrincipalPolicies, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return PrincipalPolicies{}, err
	}
	result := PrincipalPolicies{ARN: arn, Tags: map[string]string{}}
	if a.Resource == "root" {
		result.Type = "Account"
		return result, nil
	}
	db, err := s.dbs.For(a.Account)
	if err != nil {
		return result, err
	}
	var holders []policyHolder
	var tags []Tag
	var limit *AttachedPermissionsBoundary
	kind, name, _ := strings.Cut(a.Resource, "/")
	name = name[strings.LastIndex(name, "/")+1:]
	switch kind {
	case "user":
		var user userRec
		if err := getIn(ctx, db, kindUser, name, &user); err != nil {
			return result, err
		}
		result.Type, result.Username = "User", user.User.UserName
		holders = append(holders, user.policyHolder)
		tags, limit = user.User.Tags, user.User.PermissionsBoundary
		for _, groupName := range user.Groups {
			var group groupRec
			if err := getIn(ctx, db, kindGroup, groupName, &group); err != nil {
				return result, err
			}
			holders = append(holders, group.policyHolder)
		}
	case "role", "assumed-role":
		if kind == "assumed-role" {
			_, roleAndSession, _ := strings.Cut(a.Resource, "/")
			name, _, _ = strings.Cut(roleAndSession, "/")
		}
		var role roleRec
		if err := getIn(ctx, db, kindRole, name, &role); err != nil {
			return result, err
		}
		result.Type, result.ARN = "Role", role.Role.Arn
		holders = append(holders, role.policyHolder)
		tags, limit = role.Role.Tags, role.Role.PermissionsBoundary
	default:
		return result, nil
	}
	for _, tag := range tags {
		result.Tags[tag.Key] = tag.Value
	}
	for _, holder := range holders {
		for _, inline := range holder.Inline {
			doc, err := policy.Parse(inline)
			if err != nil {
				return result, err
			}
			result.Policies.Identity = append(result.Policies.Identity, doc)
		}
		for _, arn := range holder.Attached {
			doc, err := managedDocument(ctx, db, arn)
			if err != nil {
				return result, err
			}
			result.Policies.Identity = append(result.Policies.Identity, doc)
		}
	}
	if limit != nil {
		doc, err := managedDocument(ctx, db, limit.PermissionsBoundaryArn)
		if err != nil {
			return result, err
		}
		result.Policies.Boundary = []policy.Document{doc}
	}
	return result, nil
}

func managedDocument(ctx context.Context, db *sql.DB, arn string) (policy.Document, error) {
	parts, ok := parsePolicyArn(arn)
	if !ok {
		return nil, noSuch(kindPolicy, arn)
	}
	var rec policyRec
	if parts.account == "aws" {
		rec = awsManaged(arn, parts)
		if parts.name == "AdministratorAccess" {
			return policy.Parse(`{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`)
		}
	} else if err := getIn(ctx, db, kindPolicy, parts.name, &rec); err != nil {
		return nil, err
	}
	version := rec.defaultVersion()
	if version == nil {
		return nil, noSuch(kindPolicy, arn)
	}
	return policy.Parse(version.Document)
}

func (s *Service) SessionPolicies(ctx context.Context, account string, session awslocal.Session) ([]policy.Document, error) {
	if session.SessionPolicy == "" && len(session.PolicyARNs) == 0 {
		return nil, nil
	}
	docs := []policy.Document{}
	if session.SessionPolicy != "" {
		doc, err := policy.Parse(session.SessionPolicy)
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	if len(session.PolicyARNs) > 0 {
		db, err := s.dbs.For(account)
		if err != nil {
			return nil, err
		}
		for _, arn := range session.PolicyARNs {
			doc, err := managedDocument(ctx, db, arn)
			if err != nil {
				return nil, err
			}
			docs = append(docs, doc)
		}
	}
	return docs, nil
}

func (s *Service) TrustPolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	db, err := s.dbs.For(a.Account)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	var role roleRec
	if err := getIn(ctx, db, kindRole, a.Resource[strings.LastIndex(a.Resource, "/")+1:], &role); err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	if role.Role.Arn != arn {
		return awslocal.ResourcePolicy{}, noSuch(kindRole, arn)
	}
	return awslocal.ResourcePolicy{Account: a.Account, Document: role.Role.AssumeRolePolicyDocument}, nil
}

// AuthorizationARN looks up IAM names that are supplied without their path.
func (s *Service) AuthorizationARN(ctx context.Context, account, kind, name string) (string, error) {
	arn, _, err := s.resource(ctx, account, kind, name)
	return arn, err
}

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	kind, fullName, ok := strings.Cut(a.Resource, "/")
	result := awslocal.ResourcePolicy{Account: a.Account}
	if !ok || a.Account == "aws" {
		return result, nil
	}
	_, tags, err := s.resource(ctx, a.Account, kind, fullName[strings.LastIndex(fullName, "/")+1:])
	if err != nil {
		return result, err
	}
	result.Tags = make(map[string]string, len(tags))
	for _, tag := range tags {
		result.Tags[tag.Key] = tag.Value
	}
	return result, nil
}

func (s *Service) resource(ctx context.Context, account, kind, name string) (string, []Tag, error) {
	switch kind {
	case kindRole, kindUser, kindGroup, kindProfile, kindPolicy:
	default:
		return "", nil, nil
	}
	db, err := s.dbs.For(account)
	if err != nil {
		return "", nil, err
	}
	switch kind {
	case kindRole:
		var r roleRec
		err := getIn(ctx, db, kind, name, &r)
		return r.Role.Arn, r.Role.Tags, err
	case kindUser:
		var r userRec
		err := getIn(ctx, db, kind, name, &r)
		return r.User.Arn, r.User.Tags, err
	case kindGroup:
		var r groupRec
		err := getIn(ctx, db, kind, name, &r)
		return r.Group.Arn, nil, err
	case kindProfile:
		var r profileRec
		err := getIn(ctx, db, kind, name, &r)
		return r.Profile.Arn, r.Profile.Tags, err
	default:
		var r policyRec
		err := getIn(ctx, db, kind, name, &r)
		return r.Policy.Arn, r.Policy.Tags, err
	}
}

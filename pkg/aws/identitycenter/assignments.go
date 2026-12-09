package identitycenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/protocol"

	"github.com/google/uuid"
)

type assignment struct {
	AccountId, PermissionSetArn, PrincipalId, PrincipalType string
}

func (a assignment) key() string {
	return a.AccountId + "/" + a.PermissionSetArn + "/" + a.PrincipalType + "/" + a.PrincipalId
}

func roleLocation(i instance, p *permissionSet) (name, path string) {
	hash := sha256.Sum256([]byte(p.PermissionSetArn))
	name = "AWSReservedSSO_" + p.Name + "_" + hex.EncodeToString(hash[:8])
	path = "/aws-reserved/sso.amazonaws.com/"
	if i.region != "" && i.region != "us-east-1" {
		path += i.region + "/"
	}
	return name, path
}

func memberContext(ctx context.Context, i instance, account string) context.Context {
	return protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: i.region})
}

func customerARN(account string, ref fields) string {
	path := str(ref, "Path")
	if path == "" {
		path = "/"
	}
	return "arn:aws:iam::" + account + ":policy" + path + str(ref, "Name")
}

func (s *Service) provision(ctx context.Context, i instance, p *permissionSet, account string) error {
	name, path := roleLocation(i, p)
	managed := keys(p.Managed)
	for _, id := range keys(p.Customer) {
		managed = append(managed, customerARN(account, p.Customer[id]))
	}
	boundary := p.Boundary
	boundaryArn := str(boundary, "ManagedPolicyArn")
	if ref := obj(boundary, "CustomerManagedPolicyReference"); ref != nil {
		boundaryArn = customerARN(account, ref)
	}
	trust := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::%s:saml-provider/AWSSSO_aws-local"},"Action":"sts:AssumeRoleWithSAML","Condition":{"StringEquals":{"SAML:aud":"https://signin.aws.amazon.com/saml"}}}]}`, account)
	return s.iam.ProvisionManagedRole(memberContext(ctx, i, account), iam.ManagedRole{Name: name, Path: path, Trust: trust,
		Description: p.Description, Boundary: boundaryArn, Inline: p.Inline, Managed: managed, Duration: duration(p.SessionDuration)})
}

func (s *Service) event(d *directory, kind string, status fields) fields {
	id := uuid.NewString()
	status["RequestId"] = id
	status["Status"] = "SUCCEEDED"
	status["CreatedDate"] = float64(s.now().UnixMilli()) / 1000
	d.Events[kind+"/"+id] = status
	return fields{kind: status}
}

func (s *Service) registerAssignments() {
	for _, op := range []string{"CreateAccountAssignment", "DeleteAccountAssignment"} {
		s.withPermissionSet(op, true, func(ctx context.Context, d *directory, i instance, in fields, p *permissionSet) (fields, error) {
			a := assignment{str(in, "TargetId"), p.PermissionSetArn, str(in, "PrincipalId"), str(in, "PrincipalType")}
			if str(in, "TargetType") != "AWS_ACCOUNT" {
				return nil, invalid()
			}
			if a.PrincipalType != "USER" && a.PrincipalType != "GROUP" {
				return nil, invalid()
			}
			key := a.key()
			status := fields{"TargetId": a.AccountId, "TargetType": "AWS_ACCOUNT", "PrincipalId": a.PrincipalId,
				"PrincipalType": a.PrincipalType, "PermissionSetArn": a.PermissionSetArn}
			if op == "CreateAccountAssignment" {
				if _, exists := d.Assignments[key]; exists {
					return nil, conflict()
				}
				if a.PrincipalType == "USER" && d.Users[a.PrincipalId] == nil || a.PrincipalType == "GROUP" && d.Groups[a.PrincipalId] == nil {
					return nil, notFound()
				}
				ok, err := s.org.ActiveAccount(ctx, a.AccountId)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, notFound()
				}
				if err := s.provision(ctx, i, p, a.AccountId); err != nil {
					return nil, fail(400, "ValidationException", err.Error())
				}
				d.Assignments[key] = a
				return s.event(d, "AccountAssignmentCreationStatus", status), nil
			}
			if _, exists := d.Assignments[key]; !exists {
				return nil, notFound()
			}
			delete(d.Assignments, key)
			if !d.assigned(a.AccountId, a.PermissionSetArn) {
				name, path := roleLocation(i, p)
				if err := s.iam.RemoveManagedRole(memberContext(ctx, i, a.AccountId), name, path); err != nil {
					return nil, err
				}
			}
			return s.event(d, "AccountAssignmentDeletionStatus", status), nil
		})
	}
	for _, kind := range []string{"AccountAssignmentCreationStatus", "AccountAssignmentDeletionStatus", "PermissionSetProvisioningStatus"} {
		s.operation(s.admin, "Describe"+kind, false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			status := d.Events[kind+"/"+str(in, strings.TrimSuffix(kind, "Status")+"RequestId")]
			if status == nil {
				status = d.Events[kind+"/"+str(in, "ProvisionPermissionSetRequestId")]
			}
			if status == nil {
				return nil, notFound()
			}
			return fields{kind: status}, nil
		})
		s.operation(s.admin, "List"+kind, false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			items := []fields{}
			filter := str(obj(in, "Filter"), "Status")
			for _, id := range keys(d.Events) {
				status := d.Events[id]
				if strings.HasPrefix(id, kind+"/") && (filter == "" || filter == str(status, "Status")) {
					items = append(items, status)
				}
			}
			field := kind
			if kind != "PermissionSetProvisioningStatus" {
				field = "AccountAssignments" + strings.TrimPrefix(kind, "AccountAssignment")
			}
			return page(in, field, items)
		})
	}
	s.withPermissionSet("ListAccountAssignments", false, func(_ context.Context, d *directory, _ instance, in fields, p *permissionSet) (fields, error) {
		items := []assignment{}
		for _, id := range keys(d.Assignments) {
			a := d.Assignments[id]
			if a.AccountId == str(in, "AccountId") && a.PermissionSetArn == p.PermissionSetArn {
				items = append(items, a)
			}
		}
		return page(in, "AccountAssignments", items)
	})
	s.operation(s.admin, "ListAccountAssignmentsForPrincipal", false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
		items := []assignment{}
		account := str(obj(in, "Filter"), "AccountId")
		for _, id := range keys(d.Assignments) {
			a := d.Assignments[id]
			if a.PrincipalId == str(in, "PrincipalId") && a.PrincipalType == str(in, "PrincipalType") &&
				(account == "" || a.AccountId == account) {
				items = append(items, a)
			}
		}
		return page(in, "AccountAssignments", items)
	})
	s.withPermissionSet("ListAccountsForProvisionedPermissionSet", false, func(_ context.Context, d *directory, _ instance, in fields, p *permissionSet) (fields, error) {
		return page(in, "AccountIds", keys(d.accounts(p.PermissionSetArn)))
	})
	s.operation(s.admin, "ListPermissionSetsProvisionedToAccount", false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
		items := map[string]bool{}
		for _, a := range d.Assignments {
			if a.AccountId == str(in, "AccountId") {
				items[a.PermissionSetArn] = true
			}
		}
		return page(in, "PermissionSets", keys(items))
	})
	s.withPermissionSet("ProvisionPermissionSet", true, func(ctx context.Context, d *directory, i instance, in fields, p *permissionSet) (fields, error) {
		account := str(in, "TargetId")
		var accounts []string
		switch str(in, "TargetType") {
		case "AWS_ACCOUNT":
			if !d.assigned(account, p.PermissionSetArn) {
				return nil, notFound()
			}
			accounts = []string{account}
		case "ALL_PROVISIONED_ACCOUNTS":
			accounts = keys(d.accounts(p.PermissionSetArn))
		default:
			return nil, invalid()
		}
		for _, id := range accounts {
			if err := s.provision(ctx, i, p, id); err != nil {
				return nil, fail(400, "ValidationException", err.Error())
			}
		}
		out := fields{"PermissionSetArn": p.PermissionSetArn}
		if account != "" {
			out["AccountId"] = account
		}
		return s.event(d, "PermissionSetProvisioningStatus", out), nil
	})
}

func (d *directory) assigned(account, permission string) bool {
	for _, a := range d.Assignments {
		if a.AccountId == account && a.PermissionSetArn == permission {
			return true
		}
	}
	return false
}

func (d *directory) accounts(permission string) map[string]bool {
	result := map[string]bool{}
	for _, a := range d.Assignments {
		if a.PermissionSetArn == permission {
			result[a.AccountId] = true
		}
	}
	return result
}

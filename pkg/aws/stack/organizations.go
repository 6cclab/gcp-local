package stack

import (
	"context"
	"fmt"
	"maps"

	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/organizations"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func init() {
	register("organizations", 12, func(s *Stack) error {
		svc, err := organizations.Open(s.StateDir(), s.Clock())
		if err != nil {
			return err
		}
		roles := Get[*iam.Service](s, "iam")
		svc.ProvisionAccount = func(ctx context.Context, account, role, management string) error {
			ctx = protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: "us-east-1"})
			trust := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::%s:root"},"Action":"sts:AssumeRole"}]}`, management)
			return roles.ProvisionManagedRole(ctx, iam.ManagedRole{Name: role, Trust: trust, Duration: 3600,
				Managed: []string{"arn:aws:iam::aws:policy/AdministratorAccess"}})
		}
		s.OnClose(svc.Close)
		s.OnTick(svc)
		s.Add("organizations", svc.Table(), svc.Handler(), organizations.TargetPrefix)
		s.Provide("organizations", svc)
		return nil
	})
	register("account", 15, func(s *Stack) error {
		org := Get[*organizations.Service](s, "organizations")
		table, handler := org.Contacts()
		s.Add("account", table, handler)
		return nil
	})
}

func (a iamAuthorization) organizationContext(ctx context.Context, req *policy.Request, policies *policy.Policies) error {
	req.Context = maps.Clone(req.Context)
	if req.Context == nil {
		req.Context = map[string][]string{}
	}
	if req.Account != "" {
		req.Context["aws:PrincipalAccount"] = []string{req.Account}
	} else if req.PrincipalType == "Anonymous" {
		req.Context["aws:PrincipalAccount"] = []string{"anonymous"}
	}
	if req.ResourceAccount != "" {
		req.Context["aws:ResourceAccount"] = []string{req.ResourceAccount}
	}
	org, ok := Lookup[*organizations.Service](a.stack, "organizations")
	if !ok {
		return nil
	}
	controls, err := org.Authorization(ctx, req.Account, req.ResourceAccount)
	if err != nil {
		return err
	}
	delete(req.Context, "aws:PrincipalOrgID")
	delete(req.Context, "aws:PrincipalOrgPaths")
	delete(req.Context, "aws:ResourceOrgID")
	delete(req.Context, "aws:ResourceOrgPaths")
	if controls.PrincipalPath != "" {
		req.Context["aws:PrincipalOrgID"] = []string{controls.Organization}
		req.Context["aws:PrincipalOrgPaths"] = []string{controls.PrincipalPath}
	}
	if controls.ResourcePath != "" {
		req.Context["aws:ResourceOrgID"] = []string{controls.Organization}
		req.Context["aws:ResourceOrgPaths"] = []string{controls.ResourcePath}
	}
	policies.SCP, policies.RCP, policies.ManagementAccount = controls.SCP, controls.RCP, controls.Management
	return nil
}

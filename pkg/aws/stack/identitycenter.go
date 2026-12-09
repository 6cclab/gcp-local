package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/identitycenter"
	"github.com/6cclab/stackyard/pkg/aws/organizations"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

func init() {
	register("sso-admin", 13, func(s *Stack) error {
		svc, err := identitycenter.Open(s.StateDir(), s.Clock(), Get[*organizations.Service](s, "organizations"), Get[*iam.Service](s, "iam"))
		if err != nil {
			return err
		}
		s.OnClose(svc.Close)
		s.Add("sso-admin", svc.AdminTable(), svc.AdminHandler(), identitycenter.AdminTarget)
		s.Provide("sso-admin", svc)
		oidc, portal := svc.Portal(Get[*sts.Service](s, "sts"))
		s.Edge.Handle("sso-oidc", oidc)
		s.Edge.Handle("sso", portal)
		return nil
	})
	register("identitystore", 14, func(s *Stack) error {
		svc := Get[*identitycenter.Service](s, "sso-admin")
		s.Add("identitystore", svc.StoreTable(), svc.StoreHandler(), identitycenter.StoreTarget)
		return nil
	})
}

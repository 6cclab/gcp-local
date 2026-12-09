package stack

import (
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/rds"
)

func init() {
	register("rds", 46, func(s *Stack) error {
		svc := rds.Open(s.StateDir(), s.Clock(), rds.Options{Runtime: s.Runtime(), Credentials: s.Creds})
		switch s.cfg.IAMEnforcement {
		case "enforce", "log":
			auth := iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: s.cfg.IAMEnforcement}
			svc.SetConnectAuthorizer(auth.rdsConnect)
		}
		s.Add("rds", svc.Table(), svc.Handler())
		s.OnTick(svc)
		s.OnClose(svc.Close)
		s.Provide("rds", svc)
		return nil
	})
}

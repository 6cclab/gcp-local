package stack

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/eks"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

func init() {
	register("eks", 65, func(s *Stack) error {
		iamService := Get[*iam.Service](s, "iam")
		stsService := Get[*sts.Service](s, "sts")
		trust := iamAuthorization{stack: s, iam: iamService, mode: "enforce"}
		svc := eks.Open(s.StateDir(), s.Clock(), eks.Options{
			Runtime: s.Runtime(), Endpoint: s.Endpoint, VerifyToken: func(r *http.Request) (protocol.Caller, error) { return s.Edge.VerifyEKSToken(r, s.Now()) },
			RoleCredentials: func(ctx context.Context, role, source, account string) (eks.Document, error) {
				request := sts.TrustRequest{Action: "sts:AssumeRole", RoleARN: role, Principal: "pods.eks.amazonaws.com", PrincipalType: "Service",
					Context: map[string][]string{"aws:SourceArn": {source}, "aws:SourceAccount": {account}}}
				if err := trust.trust(ctx, request); err != nil {
					return nil, err
				}
				c, err := stsService.IssueServiceRoleCredentials(ctx, role, request.Principal, source, account)
				if err != nil {
					return nil, err
				}
				return eks.Document{"AccessKeyId": c.AccessKeyId, "SecretAccessKey": c.SecretAccessKey, "Token": c.SessionToken, "Expiration": c.Expiration.Time}, nil
			},
		})
		s.OnClose(svc.Close)
		s.Add("eks", svc.Table(), svc.Handler())
		s.Provide("eks", svc)
		if !slices.Contains(s.cfg.Disabled, "eks") {
			s.OnTick(svc)
			s.Edge.HandlePathPrefix("/_aws-local/eks/", svc.AuxiliaryHandler())
			stsService.SetLocalWebIdentity(svc.OIDCDiscovery, iamService.OIDCClientIDs, trust.trust, func(ctx context.Context, role string) bool {
				binding, err := iamService.TrustPolicy(ctx, role)
				return err == nil && strings.Contains(binding.Document, "/_aws-local/eks/oidc/")
			})
			iamService.SetLocalOIDCIssuer(func(issuer string) bool { return svc.OIDCDiscovery(issuer) != "" })
		}
		return nil
	})
}

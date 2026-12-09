package cognito

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// LoadBalancerClient resolves the local hosted UI and the client secret an
// ALB authenticate-cognito action uses, for a pool in the load balancer's own
// account and region.
func (s *Service) LoadBalancerClient(ctx context.Context, account, region, arn, clientID, domain string) (string, string, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "cognito-idp" || a.Account != account || a.Region != region || !strings.HasPrefix(a.Resource, "userpool/") {
		return "", "", invalidParam("Invalid user pool ARN.")
	}
	id := strings.TrimPrefix(a.Resource, "userpool/")
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: region})
	sc, p, err := s.findPool(ctx, id)
	if err != nil {
		return "", "", err
	}
	if domain == "" || sc.account != account || p.Pool.Domain != domain && p.Pool.CustomDomain != domain {
		return "", "", invalidParam("Invalid user pool domain.")
	}
	client, err := getObj[userPoolClient](ctx, sc.db, id, "client", clientID)
	if err != nil || client == nil || client.ClientSecret == "" {
		return "", "", invalidParam("A user pool client with a secret is required.")
	}
	return s.issuer(id), client.ClientSecret, nil
}

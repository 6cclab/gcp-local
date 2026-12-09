package stack

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ecrReplication checks that a registry in another account lets the source
// registry's account replicate into it: the destination's registry policy
// must allow the account root the action on the destination repository, as
// AWS requires of a cross-account replication destination.
func (a iamAuthorization) ecrReplication(ctx context.Context, action, sourceAccount, repositoryARN, registryPolicy string) error {
	root := "arn:aws:iam::" + sourceAccount + ":root"
	caller := protocol.Caller{Account: sourceAccount, Arn: root}
	principal := iam.PrincipalPolicies{ARN: root, Type: "Account"}
	var policies policy.Policies
	if registryPolicy != "" {
		doc, err := policy.Parse(registryPolicy)
		if err != nil {
			return a.failure("ecr", "aws-local couldn't evaluate the registry policy.")
		}
		policies.Resource = []policy.Document{doc}
	}
	req := makeRequest(caller, principal, action, repositoryARN, contextKeys(caller, principal, a.stack.Now()))
	req.RequireResource = true
	return a.check(ctx, "ecr", req, policies)
}

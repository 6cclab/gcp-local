package eks

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// AuthorizationResource resolves the ARN of an existing child resource. EKS
// requests carry names while the IAM ARNs end in assigned identifiers.
func (s *Service) AuthorizationResource(ctx context.Context, caller protocol.Caller, op string, fields map[string]any) string {
	if strings.HasPrefix(op, "Create") || strings.HasPrefix(op, "List") {
		return ""
	}
	in := Document(fields)
	name := in.str("clusterName")
	if name == "" {
		name = in.str("name")
	}
	var spec resource
	switch {
	case in.str("nodegroupName") != "":
		spec = nodegroup
	case in.str("addonName") != "" && op != "DescribeAddonVersions":
		spec = addon
	case in.str("fargateProfileName") != "":
		spec = fargate
	case in.str("principalArn") != "":
		spec = access
	case in.str("associationId") != "":
		spec = association
	default:
		return ""
	}
	sc, err := s.scope(caller.Account, caller.Region, name)
	if err != nil {
		return ""
	}
	d, err := sc.get(ctx, spec.kind, in.str(spec.key))
	if err != nil {
		return ""
	}
	return d.str(spec.kind + "Arn")
}

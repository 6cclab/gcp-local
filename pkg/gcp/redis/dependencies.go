package redis

import (
	"errors"
	"strings"

	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/kms"
)

type KeyChecker interface {
	CheckKey(name, member string) (string, error)
}

func (s *Service) checkDependencies(n instanceName, inst *redispb.Instance) error {
	private := inst.ConnectMode == redispb.Instance_PRIVATE_SERVICE_ACCESS
	// Every Google project starts with a default network, which gcp-local
	// doesn't create, so the default is taken as there unless private
	// service access needs its reserved range.
	if s.opts.CheckNetwork != nil && (private || !isDefaultNetwork(inst.AuthorizedNetwork)) {
		if err := s.opts.CheckNetwork(n.Project, inst.AuthorizedNetwork, inst.ReservedIpRange, private); err != nil {
			return status.Errorf(codes.InvalidArgument, "%v", err)
		}
	}
	key := inst.CustomerManagedKey
	if key == "" {
		return nil
	}
	parts := strings.Split(key, "/")
	if len(parts) != 8 || parts[0] != "projects" || parts[2] != "locations" || parts[4] != "keyRings" || parts[6] != "cryptoKeys" {
		return status.Error(codes.InvalidArgument, "Specify a CryptoKey resource name for customer_managed_key.")
	}
	if parts[3] != n.Location {
		return status.Error(codes.InvalidArgument, "The KMS key must be in the same region as the instance.")
	}
	if s.opts.Keys == nil {
		return status.Error(codes.FailedPrecondition, "Cloud KMS is disabled.")
	}
	member := ""
	if s.opts.EnforceIAM {
		member = inst.PersistenceIamIdentity
	}
	_, err := s.opts.Keys.CheckKey(key, member)
	switch {
	case errors.Is(err, kms.ErrKeyDenied):
		return status.Errorf(codes.PermissionDenied, "%s needs %s on %s.", member, kms.EncrypterRole, key)
	case err != nil:
		return status.Errorf(codes.FailedPrecondition, "The KMS key cannot be used: %v", err)
	default:
		return nil
	}
}

// isDefaultNetwork reports whether a network reference names a project's
// default network.
func isDefaultNetwork(network string) bool {
	return network == "default" || strings.HasSuffix(network, "/global/networks/default")
}

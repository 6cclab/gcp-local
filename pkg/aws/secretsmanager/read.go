package secretsmanager

import (
	"context"
	"fmt"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ReadSecretString returns the current string value of the secret an ARN
// names, for services that keep a credential in a secret (ECR pull through
// cache rules). It doesn't check the caller's IAM permissions.
func (s *Service) ReadSecretString(ctx context.Context, arn string) (string, error) {
	if _, ok := protocol.LookupCaller(ctx); !ok {
		ctx = protocol.WithCaller(ctx, protocol.Caller{})
	}
	value, err := s.getValue(ctx, &getValueIn{SecretId: arn})
	if err != nil {
		return "", err
	}
	if value.SecretString == nil {
		return "", fmt.Errorf("secret %s holds binary data, not a string", arn)
	}
	return *value.SecretString, nil
}

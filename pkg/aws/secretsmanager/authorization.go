package secretsmanager

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) AuthorizationSecret(ctx context.Context, name string) (string, error) {
	secret, err := s.read(ctx, name)
	if err != nil {
		return "", err
	}
	return secret.ARN, nil
}

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: a.Account, Region: a.Region})
	secret, err := s.read(ctx, arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: secret.account(), Document: secret.Policy, Tags: map[string]string{}}
	for _, tag := range secret.Tags {
		result.Tags[tag.Key] = tag.Value
	}
	return result, nil
}

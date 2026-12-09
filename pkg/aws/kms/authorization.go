package kms

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) AuthorizationKey(ctx context.Context, ref string) (string, error) {
	key, t, err := s.lookup(ctx, protocol.CallerFrom(ctx), ref)
	if err != nil {
		return "", err
	}
	return keyArn(t.region, t.account, key.Meta.KeyId), nil
}

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	key, t, err := s.lookup(ctx, protocol.Caller{}, arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: t.account, Document: key.Policy, Tags: map[string]string{}}
	for _, tag := range key.Tags {
		result.Tags[tag.TagKey] = tag.TagValue
	}
	return result, nil
}

// AuthorizationCiphertextKey resolves the key named by a ciphertext when
// Decrypt or ReEncrypt omits an explicit source key.
func (s *Service) AuthorizationCiphertextKey(ctx context.Context, ref string, ciphertext []byte) (string, error) {
	if ref == "" {
		var err error
		ref, err = blobKeyID(ciphertext)
		if err != nil {
			return "", kerr("InvalidCiphertextException", "The ciphertext isn't one aws-local made.")
		}
	}
	return s.AuthorizationKey(ctx, ref)
}

func (s *Service) SetForwardedAuthorization(authorize func(context.Context, string, string, string, string) error) {
	s.authorizeForwarded = authorize
}

func (s *Service) checkForwarded(ctx context.Context, caller protocol.Caller, action, reference string, ciphertext []byte) error {
	if s.authorizeForwarded == nil {
		return nil
	}
	if _, ok := awslocal.ForwardedCallFrom(ctx); !ok {
		return nil
	}
	if reference == "" && action == "kms:Decrypt" {
		key, err := blobKeyID(ciphertext)
		if err != nil {
			return kerr("InvalidCiphertextException", "The ciphertext isn't one aws-local made.")
		}
		reference = key
	}
	key, target, err := s.lookup(ctx, caller, reference)
	if err != nil {
		return err
	}
	return s.authorizeForwarded(ctx, action, key.Meta.Arn, target.account, target.region)
}

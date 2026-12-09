package kinesis

import (
	"context"
	"errors"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// KeyService is KMS, as stream encryption uses it.
type KeyService interface {
	// CheckKey fails when the key is missing, disabled or pending deletion.
	CheckKey(ctx context.Context, account, region, keyID string) error
	// UseKey is CheckKey after the IAM check of action on the caller.
	UseKey(ctx context.Context, account, region, keyID, action string) error
}

// SetKeyService says where customer managed keys are looked up. Without it, a
// stream's key isn't checked. Call it before the service takes requests.
func (s *Service) SetKeyService(k KeyService) { s.keys = k }

// awsManagedKey is the key Kinesis uses for "alias/aws/kinesis": AWS owns it,
// so there is nothing to look up or authorize.
const awsManagedKey = "alias/aws/kinesis"

// kmsError gives a KMS failure the name Kinesis reports it under.
func kmsError(err error) error {
	var api *protocol.Error
	if !errors.As(err, &api) {
		return err
	}
	switch api.Code {
	case "DisabledException":
		return apiError("KMSDisabledException", "%s", api.Message)
	case "NotFoundException":
		return apiError("KMSNotFoundException", "%s", api.Message)
	case "KMSInvalidStateException":
		return apiError("KMSInvalidStateException", "%s", api.Message)
	case "AccessDeniedException", "AccessDenied":
		return apiError("KMSAccessDeniedException", "%s", api.Message)
	}
	return err
}

// checkKey is StartStreamEncryption's look at the key: it must exist and be
// enabled.
func (s *Service) checkKey(ctx context.Context, l location, key string) error {
	if s.keys == nil || key == awsManagedKey {
		return nil
	}
	return kmsError(s.keys.CheckKey(ctx, l.Account, l.Region, key))
}

// useKey checks what a request needs of the stream's key: kms:GenerateDataKey
// to put records, kms:Decrypt to read them. The key must be enabled, and
// under IAM enforcement the caller's policies must allow the action, as AWS
// requires of producers and consumers of an encrypted stream.
func (s *Service) useKey(ctx context.Context, l location, st *stream, action string) error {
	if s.keys == nil || st.Key == "" || st.Key == awsManagedKey {
		return nil
	}
	ctx = awslocal.WithForwardedCall(ctx, awslocal.ForwardedCall{
		Service: "kinesis", SourceARN: l.arn(), EncryptionContext: map[string]string{"aws:kinesis:arn": l.arn()},
	})
	return kmsError(s.keys.UseKey(ctx, l.Account, l.Region, st.Key, action))
}

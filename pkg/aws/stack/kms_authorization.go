package stack

import (
	"context"
	"encoding/base64"
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/stack/authorization"
)

func (a iamAuthorization) kmsCryptAuthorization(ctx context.Context, r *http.Request, operation string, caller protocol.Caller, principal iam.PrincipalPolicies, fields map[string]any) error {
	service := Get[*kms.Service](a.stack, "kms")
	encoded, _ := fields["CiphertextBlob"].(string)
	ciphertext, _ := base64.StdEncoding.DecodeString(encoded)
	useKey := func(key, action string, encryptionContext any) error {
		values := map[string]any{"EncryptionContext": encryptionContext}
		if action == "kms:ReEncryptFrom" {
			values["EncryptionAlgorithm"] = fields["SourceEncryptionAlgorithm"]
		} else if action == "kms:ReEncryptTo" {
			values["EncryptionAlgorithm"] = fields["DestinationEncryptionAlgorithm"]
		} else {
			values["EncryptionAlgorithm"] = fields["EncryptionAlgorithm"]
		}
		scope := a.requestContext(ctx, r, caller, principal, "kms", values)
		authorization.ConditionInputs(action, values, scope)
		return a.check(ctx, "kms", makeRequest(caller, principal, action, key, scope), principal.Policies)
	}
	if operation == "Decrypt" {
		ref, _ := fields["KeyId"].(string)
		key, err := service.AuthorizationCiphertextKey(ctx, ref, ciphertext)
		if err != nil {
			return err
		}
		return useKey(key, "kms:Decrypt", fields["EncryptionContext"])
	}
	source, _ := fields["SourceKeyId"].(string)
	key, err := service.AuthorizationCiphertextKey(ctx, source, ciphertext)
	if err != nil {
		return err
	}
	if err := useKey(key, "kms:ReEncryptFrom", fields["SourceEncryptionContext"]); err != nil {
		return err
	}
	destination, _ := fields["DestinationKeyId"].(string)
	key, err = service.AuthorizationKey(ctx, destination)
	if err != nil {
		return err
	}
	return useKey(key, "kms:ReEncryptTo", fields["DestinationEncryptionContext"])
}

func (a iamAuthorization) kmsForwarded(ctx context.Context, action, key, account, region string) error {
	call, _ := awslocal.ForwardedCallFrom(ctx)
	caller, ok := protocol.LookupCaller(ctx)
	if !ok {
		return nil
	}
	principal, err := a.principal(ctx, caller)
	if err != nil {
		return a.failure("kms", "aws-local couldn't evaluate the caller's IAM policies.")
	}
	scope := contextKeys(caller, principal, a.stack.Now())
	scope["kms:ViaService"] = []string{call.Service + "." + region + ".amazonaws.com"}
	scope["kms:CallerAccount"] = []string{caller.Account}
	scope["aws:CalledVia"] = []string{call.Service + ".amazonaws.com"}
	scope["aws:SourceArn"] = []string{call.SourceARN}
	scope["aws:SourceAccount"] = []string{account}
	for k, v := range call.EncryptionContext {
		scope["kms:EncryptionContext:"+k] = []string{v}
		scope["kms:EncryptionContextKeys"] = append(scope["kms:EncryptionContextKeys"], k)
	}
	return a.check(ctx, "kms", makeRequest(caller, principal, action, key, scope), principal.Policies)
}

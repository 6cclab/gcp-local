package stack

import (
	"context"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/kms"
)

// grantOperationField and grantIDKey carry what the grant checks need from
// the request to the authorizer: that the call is a grant operation, and
// which grant a RetireGrant names. grantIDKey is the only one that reaches
// the policy context, under a name no IAM policy can write.
const (
	grantOperationField = "aws-local:grant-operation"
	grantIDKey          = "aws-local:GrantId"
)

// kmsGrantFields prepares a KMS request for the grant checks: it refuses
// grant tokens aws-local didn't issue, and resolves the grant token of a
// RetireGrant to the key and grant it names, so the key is the resource
// that's authorized.
func kmsGrantFields(operation string, fields map[string]any) error {
	if tokens, ok := fields["GrantTokens"].([]any); ok {
		var list []string
		for _, t := range tokens {
			if s, ok := t.(string); ok {
				list = append(list, s)
			}
		}
		if err := kms.ValidateGrantTokens(list); err != nil {
			return err
		}
	}
	switch operation {
	case "CreateGrant", "ListGrants", "RevokeGrant", "RetireGrant":
		fields[grantOperationField] = true
	}
	if operation == "RetireGrant" {
		if token, _ := fields["GrantToken"].(string); token != "" {
			key, grant, err := kms.GrantTokenTarget(token)
			if err != nil {
				return err
			}
			fields["KeyId"], fields["GrantId"] = key, grant
		}
	}
	return nil
}

// kmsGrantContext adds the condition keys of grant requests: CreateGrant's
// kms:GranteePrincipal, kms:RetiringPrincipal, kms:GrantOperations and
// kms:GrantConstraintType, and kms:GrantIsForAWSResource, which is true for
// a grant an AWS service makes on the caller's behalf.
func kmsGrantContext(r *http.Request, fields map[string]any, keys map[string][]string) {
	for field, key := range map[string]string{"GranteePrincipal": "kms:Grantee", "RetiringPrincipal": "kms:Retiring"} {
		principal, _ := fields[field].(string)
		if principal == "" {
			continue
		}
		if field == "RetiringPrincipal" {
			keys["kms:RetiringPrincipal"] = []string{principal}
		} else {
			keys["kms:GranteePrincipal"] = []string{principal}
		}
		if kms.IsServicePrincipal(principal) {
			keys[key+"ServicePrincipal"] = []string{principal}
		}
	}
	if operations, ok := fields["Operations"].([]any); ok {
		for _, op := range operations {
			if name, ok := op.(string); ok {
				keys["kms:GrantOperations"] = append(keys["kms:GrantOperations"], name)
			}
		}
	}
	if constraints, ok := fields["Constraints"].(map[string]any); ok {
		if kind := kms.GrantConstraintType(constraints); kind != "" {
			keys["kms:GrantConstraintType"] = []string{kind}
		}
	}
	if fields[grantOperationField] == true {
		_, forwarded := awslocal.ForwardedCallFrom(r.Context())
		keys["kms:GrantIsForAWSResource"] = []string{map[bool]string{true: "true", false: "false"}[forwarded]}
	}
	if id, _ := fields["GrantId"].(string); id != "" {
		keys[grantIDKey] = []string{id}
	}
}

// kmsGrantAllows is the grant half of KMS authorization. It runs after the
// key policy and the caller's IAM policies have allowed nothing and denied
// nothing: a grant to the caller that lists the operation, and whose
// constraints the request's encryption context meets, allows it with no key
// policy or IAM statement, as in AWS.
func (a iamAuthorization) kmsGrantAllows(ctx context.Context, req policy.Request) bool {
	encryptionContext := map[string]string{}
	for key, values := range req.Context {
		if name, ok := strings.CutPrefix(key, "kms:EncryptionContext:"); ok && len(values) > 0 {
			encryptionContext[name] = values[0]
		}
	}
	var grantID string
	if ids := req.Context[grantIDKey]; len(ids) > 0 {
		grantID = ids[0]
	}
	return Get[*kms.Service](a.stack, "kms").GrantAllows(ctx, req.Resource, []string{req.Principal, req.PrincipalARN},
		strings.TrimPrefix(req.Action, "kms:"), encryptionContext, grantID)
}

package stack

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// rdsConnect is the rds-db:connect check of IAM database authentication: the
// principal that signed the token needs the action on the dbuser ARN. A
// placeholder key acts as its account's root, as at the edge.
func (a iamAuthorization) rdsConnect(ctx context.Context, accessKey, resource string) error {
	caller := a.callerForKey(accessKey)
	principal, err := a.principal(ctx, caller)
	if err != nil {
		return a.failure("rds-db", "aws-local couldn't evaluate the caller's IAM policies.")
	}
	keys := contextKeys(caller, principal, a.stack.Now())
	if session, ok := a.session(ctx, accessKey); ok {
		a.mfaKeys(keys, session)
	}
	keys["aws:SecureTransport"] = []string{"true"}
	return a.check(ctx, "rds-db", makeRequest(caller, principal, "rds-db:connect", resource, keys), principal.Policies)
}

// callerForKey is who an access key acts as, resolved as the edge does.
func (a iamAuthorization) callerForKey(accessKey string) protocol.Caller {
	if id, ok := a.stack.Creds.Lookup(accessKey); ok {
		return protocol.Caller{AccessKey: accessKey, Account: id.Account, Arn: id.Arn, UserID: id.UserID}
	}
	account := awslocal.DefaultAccount
	if awslocal.ValidAccount(accessKey) {
		account = accessKey
	}
	return protocol.Caller{AccessKey: accessKey, Account: account, Arn: "arn:aws:iam::" + account + ":root", UserID: account}
}

package cloudformation

import (
	"context"
	"encoding/json"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// OperationIdentity contains identity and policy metadata, without credentials.
type OperationIdentity struct {
	PrincipalARN, UserID, RoleARN string
	Session                       awslocal.Session
	Authenticated                 bool
}

type Authorization struct {
	Capture    func(context.Context, string) OperationIdentity
	AssumeRole func(context.Context, string, string) (context.Context, error)
	Authorizer func(context.Context, string) protocol.Authorizer
}

func (s *Service) operationIdentity(ctx context.Context, r *record, role string) (*OperationIdentity, error) {
	if s.authorization == nil || !protocol.HasAuthorizer(ctx) {
		return nil, nil
	}
	if role == "" {
		role = r.View.RoleARN
	}
	if role != "" {
		if _, err := s.authorization.AssumeRole(ctx, role, r.View.StackId); err != nil {
			return nil, invalid("Role %s is invalid or cannot be assumed", role)
		}
	}
	identity := s.authorization.Capture(ctx, role)
	return &identity, nil
}

func (s *Service) providerContext(ctx context.Context, identity OperationIdentity, source string) (context.Context, error) {
	if identity.RoleARN != "" {
		var err error
		ctx, err = s.authorization.AssumeRole(ctx, identity.RoleARN, source)
		if err != nil {
			return ctx, err
		}
	} else {
		caller := protocol.CallerFrom(ctx)
		caller.Arn, caller.UserID, caller.AccessKey = identity.PrincipalARN, identity.UserID, ""
		if identity.Authenticated {
			// A request-local marker lets the shared evaluator recognize an
			// authenticated principal and retrieve the captured session policy.
			caller.AccessKey = "cloudformation"
			ctx = awslocal.WithRequestSession(ctx, caller.AccessKey, identity.Session)
		}
		ctx = protocol.WithCaller(ctx, caller)
	}
	return providers.WithAuthorizer(ctx, func(service string) protocol.Authorizer {
		return s.authorization.Authorizer(ctx, service)
	}), nil
}

type pendingOperation struct {
	Identity                              OperationIdentity
	Action, Token, OnFailure, ChangeSetID string
	Next                                  revision
	Retain                                []string
	Imports                               []resourceImport
	Previous                              map[string]resource
	RollbackReason                        string
	Removed                               []string
	Cleaned                               map[string]bool
	Policy                                *string
}

// Resume requeues persisted operations after the stack has opened its services
// and configured the authorizer.
func (s *Service) Resume(stateDir string) error {
	if s.authorization == nil {
		return nil
	}
	accounts, err := awslocal.ListAccounts(stateDir)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, account := range accounts {
		if err := s.resumeAccount(account); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) resumeAccount(account string) error {
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT region, data FROM cfn_stacks WHERE json_type(CAST(data AS TEXT), '$.Pending') = 'object' ORDER BY rowid`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		caller := protocol.Caller{Account: account}
		var data []byte
		var r record
		if err := rows.Scan(&caller.Region, &data); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		p := r.Pending
		if s.running[r.View.StackId] == nil {
			s.queueJob(caller, &r, job{action: p.Action, next: p.Next, retain: p.Retain, imports: p.Imports,
				token: p.Token, onFailure: p.OnFailure, changeSetID: p.ChangeSetID, policy: p.Policy})
		}
	}
	return rows.Err()
}

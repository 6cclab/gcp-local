package lambda

import (
	"context"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type ExecutionCredentials func(context.Context, string, string, string) (accessKey, secret, token string, expires time.Time, err error)

func (s *Service) SetExecutionCredentials(issue ExecutionCredentials) {
	s.opts.ExecutionCredentials = issue
}

func (s *Service) ResourcePolicy(_ context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: a.Account}
	if !strings.HasPrefix(a.Resource, "function:") {
		return result, nil
	}
	caller := protocol.Caller{Account: a.Account, Region: a.Region}
	ref, err := resolve(caller, arn, "")
	if err != nil {
		return result, err
	}
	db, err := s.store(caller)
	if err != nil {
		return result, err
	}
	result.Tags = map[string]string{}
	tags, err := db.get("tags", ref.name, "")
	if err != nil && !isMissing(err) {
		return result, err
	}
	for name, value := range tags {
		if text, ok := value.(string); ok {
			result.Tags[name] = text
		}
	}
	if ref.qualifier != "$LATEST" {
		doc, err := policyOperation(db, ref, "GetPolicy", nil)
		if err != nil && !isMissing(err) {
			return result, err
		}
		result.Document = doc.str("Policy")
	}
	return result, nil
}

func (in *input) AuthorizationFields() map[string]any { return in.fields }

func (s *Service) SetMappingAuthorization(authorize func(context.Context, string, string, string, string, []string) error) {
	s.opts.MappingAuthorization = authorize
}

type functionURLContextKey struct{}

// FunctionURLAuthType returns the authentication mode of a function URL invocation.
func FunctionURLAuthType(ctx context.Context) (string, bool) {
	mode, ok := ctx.Value(functionURLContextKey{}).(string)
	return mode, ok
}

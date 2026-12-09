package acm

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ResourcePolicy supplies ACM certificate tags and origin to IAM.
func (s *Service) ResourcePolicy(_ context.Context, arn string) (awslocal.ResourcePolicy, error) {
	id, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: id.Account}
	if strings.HasSuffix(id.Resource, "/*") {
		return result, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return result, nil
	}
	db, err := s.dbs.For(id.Account)
	if err != nil {
		return result, err
	}
	r, err := load(db, protocol.Caller{Account: id.Account, Region: id.Region}, arn)
	if err != nil {
		return result, err
	}
	result.Tags = map[string]string{}
	for _, tag := range r.Tags {
		result.Tags[tag.Key] = tag.Value
	}
	origin := "AWS_MANAGED"
	if r.Method == "" {
		origin = "CUSTOMER_PROVIDED"
	}
	result.Context = map[string][]string{"acm:CertificateKeyPairOrigin": {origin}}
	return result, nil
}

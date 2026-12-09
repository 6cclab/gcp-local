package elbv2

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// ResourcePolicy supplies tag conditions for ELB identity policies.
func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	policy := awslocal.ResourcePolicy{Account: a.Account}
	if strings.HasSuffix(arn, "/*") {
		return policy, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return policy, nil
	}
	db, err := s.dbs.For(a.Account)
	if err != nil {
		return policy, err
	}
	items, err := load(ctx, db, a.Region)
	if err != nil {
		return policy, err
	}
	if item := items[arn]; item != nil {
		policy.Tags = item.Tags
		policy.Context = map[string][]string{}
		for key, value := range item.Tags {
			policy.Context[Name+":ResourceTag/"+key] = []string{value}
		}
	}
	return policy, nil
}

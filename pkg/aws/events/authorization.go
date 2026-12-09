package events

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: a.Account}
	name, ok := strings.CutPrefix(a.Resource, "event-bus/")
	if !ok {
		return result, nil
	}
	db, err := s.dbs.For(a.Account)
	if err != nil {
		return result, err
	}
	bus, err := requireBus(ctx, db, a.Region, name)
	result.Document, result.Tags = bus.Policy, bus.Tags
	return result, err
}

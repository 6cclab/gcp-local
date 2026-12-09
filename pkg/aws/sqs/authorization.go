package sqs

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	ref, err := refFromARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	db, err := s.dbs.For(ref.account)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	q, err := loadQueue(ctx, db, ref)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	return awslocal.ResourcePolicy{Account: ref.account, Document: q.attrs["Policy"], Tags: q.tags}, nil
}

package sns

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	ref, err := parseTopicARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	db, err := s.dbs.For(ref.account)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	topic, err := loadTopic(ctx, db, ref)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	return awslocal.ResourcePolicy{Account: ref.account, Document: topic.attrs["Policy"], Tags: topic.tags}, nil
}

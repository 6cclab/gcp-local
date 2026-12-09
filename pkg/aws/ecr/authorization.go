package ecr

import (
	"context"
	"database/sql"
	"errors"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) ResourcePolicy(_ context.Context, arn string) (awslocal.ResourcePolicy, error) {
	db, ref, tags, err := s.readTags(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: ref.account, Tags: map[string]string{}}
	for _, tag := range tags {
		result.Tags[tag.Key] = tag.Value
	}
	err = load(db, ref.region, "repositoryPolicy", ref.name, &result.Document)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return result, err
}

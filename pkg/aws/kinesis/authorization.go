package kinesis

import (
	"context"
	"database/sql"
	"errors"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// ResourcePolicy returns the resource-based policy of a stream or one of its
// consumers, for the IAM check of a request that names its ARN. A stream with
// no policy has an empty Document.
func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	l, suffix, err := arnLocation(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	out := awslocal.ResourcePolicy{Account: l.Account, Tags: map[string]string{}}
	err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, l)
		if err != nil {
			return err
		}
		out.Tags, out.Document = st.Tags, st.Policy
		if suffix != "" {
			c, err := findConsumer(l, st, "", arn)
			if err != nil {
				return err
			}
			out.Tags, out.Document = c.Tags, c.Policy
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return out, err
}

// AuthorizationStream returns the ARN of the stream a shard iterator reads,
// so that GetRecords is checked against the stream's policy.
func (s *Service) AuthorizationStream(_ context.Context, iterator string) (string, error) {
	c, err := decodeCursor(s.key, iterator, "ShardIterator", s.now())
	if err != nil {
		return "", err
	}
	return c.Location.arn(), nil
}

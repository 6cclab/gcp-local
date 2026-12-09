package logs

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: a.Account}
	db, err := s.db(a.Account)
	if err != nil {
		return result, err
	}
	records, err := listRecs[policyRec](ctx, db, kindPolicy, a.Region, "")
	if err != nil {
		return result, err
	}
	var statements []json.RawMessage
	group, _, _ := strings.Cut(arn, ":log-stream:")
	for _, rec := range records {
		if rec.V.ResourceArn != "" && strings.TrimSuffix(rec.V.ResourceArn, ":*") != strings.TrimSuffix(group, ":*") {
			continue
		}
		var doc struct{ Statement json.RawMessage }
		if err := json.Unmarshal([]byte(rec.V.Document), &doc); err != nil {
			return result, err
		}
		if len(doc.Statement) == 0 {
			continue
		}
		if doc.Statement[0] == '[' {
			var list []json.RawMessage
			if err := json.Unmarshal(doc.Statement, &list); err != nil {
				return result, err
			}
			statements = append(statements, list...)
		} else {
			statements = append(statements, doc.Statement)
		}
	}
	if len(statements) > 0 {
		data, err := json.Marshal(map[string]any{"Statement": statements})
		if err != nil {
			return result, err
		}
		result.Document = string(data)
	}
	return result, nil
}

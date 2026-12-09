package logs

import (
	"context"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func (s *Service) ReadLogEvents(ctx context.Context, account, region string, start, end time.Time, visit func(awslocal.LogEvent)) error {
	db, err := s.db(account)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT grp,ts,msg FROM logs_events WHERE region=? AND ts>=? AND ts<? ORDER BY ts,id`, region, start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var event awslocal.LogEvent
		var ms int64
		if err := rows.Scan(&event.Group, &ms, &event.Message); err != nil {
			return err
		}
		event.Timestamp = time.UnixMilli(ms)
		visit(event)
	}
	return rows.Err()
}

package logs

import (
	"context"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type streamIn struct {
	LogGroupName  string `json:"logGroupName"`
	LogStreamName string `json:"logStreamName"`
}

type describeLogStreamsIn struct {
	LogGroupName        *string `json:"logGroupName"`
	LogGroupIdentifier  *string `json:"logGroupIdentifier"`
	LogStreamNamePrefix *string `json:"logStreamNamePrefix"`
	OrderBy             string  `json:"orderBy"`
	Descending          bool    `json:"descending"`
	NextToken           *string `json:"nextToken"`
	Limit               *int32  `json:"limit"`
}

type logStream struct {
	LogStreamName       string `json:"logStreamName"`
	CreationTime        int64  `json:"creationTime"`
	FirstEventTimestamp *int64 `json:"firstEventTimestamp,omitempty"`
	LastEventTimestamp  *int64 `json:"lastEventTimestamp,omitempty"`
	LastIngestionTime   *int64 `json:"lastIngestionTime,omitempty"`
	UploadSequenceToken string `json:"uploadSequenceToken,omitempty"`
	Arn                 string `json:"arn"`
	StoredBytes         int64  `json:"storedBytes"`
}

type describeLogStreamsOut struct {
	LogStreams []logStream `json:"logStreams"`
	NextToken  *string     `json:"nextToken,omitempty"`
}

func (s *Service) registerStreams() {
	protocol.Register(s.table, "CreateLogStream", s.createLogStream)
	protocol.Register(s.table, "DeleteLogStream", s.deleteLogStream)
	protocol.Register(s.table, "DescribeLogStreams", s.describeLogStreams)
}

func (s *Service) createLogStream(ctx context.Context, in *streamIn) (*empty, error) {
	if err := checkStreamName(in.LogStreamName); err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := s.requireGroup(ctx, tx, c.Region, in.LogGroupName); err != nil {
		return nil, err
	}
	var existing streamRec
	if ok, err := getRec(ctx, tx, kindStream, c.Region, in.LogGroupName, in.LogStreamName, &existing); err != nil {
		return nil, err
	} else if ok {
		return nil, exists("log stream")
	}
	if err := putRec(ctx, tx, kindStream, c.Region, in.LogGroupName, in.LogStreamName, streamRec{Created: s.nowMillis()}); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) deleteLogStream(ctx context.Context, in *streamIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := s.requireGroup(ctx, tx, c.Region, in.LogGroupName); err != nil {
		return nil, err
	}
	ok, err := delRec(ctx, tx, kindStream, c.Region, in.LogGroupName, in.LogStreamName)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("log stream")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM logs_events WHERE region = ? AND grp = ? AND stream = ?`, c.Region, in.LogGroupName, in.LogStreamName); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) describeLogStreams(ctx context.Context, in *describeLogStreamsIn) (*describeLogStreamsOut, error) {
	group, err := groupFrom(in.LogGroupName, in.LogGroupIdentifier)
	if err != nil {
		return nil, err
	}
	orderBy := in.OrderBy
	if orderBy == "" {
		orderBy = "LogStreamName"
	}
	if orderBy != "LogStreamName" && orderBy != "LastEventTime" {
		return nil, invalid("1 validation error detected: Value '%s' at 'orderBy' failed to satisfy constraint: Member must satisfy enum value set: [LogStreamName, LastEventTime]", orderBy)
	}
	if orderBy == "LastEventTime" && in.LogStreamNamePrefix != nil {
		return nil, invalid("Cannot order by LastEventTime with a logStreamNamePrefix.")
	}
	start, n, err := page(in.NextToken, in.Limit, 50, 50)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireGroup(ctx, db, c.Region, group); err != nil {
		return nil, err
	}
	recs, err := listRecs[streamRec](ctx, db, kindStream, c.Region, group)
	if err != nil {
		return nil, err
	}
	var all []row[streamRec]
	for _, r := range recs {
		if in.LogStreamNamePrefix == nil || strings.HasPrefix(r.Name, *in.LogStreamNamePrefix) {
			all = append(all, r)
		}
	}
	less := func(i, j int) bool { return all[i].Name < all[j].Name }
	if orderBy == "LastEventTime" {
		// Streams that never got an event sort first, as in AWS.
		less = func(i, j int) bool {
			if all[i].V.Last != all[j].V.Last {
				return all[i].V.Last < all[j].V.Last
			}
			return all[i].Name < all[j].Name
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if in.Descending {
			return less(j, i)
		}
		return less(i, j)
	})
	streams := make([]logStream, len(all))
	for i, r := range all {
		ls := logStream{
			LogStreamName: r.Name, CreationTime: r.V.Created, StoredBytes: r.V.StoredBytes,
			Arn: awslocal.MakeARN("logs", c.Region, c.Account, "log-group:"+group+":log-stream:"+r.Name),
		}
		if r.V.First != 0 {
			ls.FirstEventTimestamp, ls.LastEventTimestamp, ls.LastIngestionTime = &r.V.First, &r.V.Last, &r.V.LastIngest
		}
		streams[i] = ls
	}
	pageOut, next := slice(streams, start, n)
	return &describeLogStreamsOut{LogStreams: pageOut, NextToken: next}, nil
}

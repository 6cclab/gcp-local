package logs

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const (
	maxEventsPerPut = 10000
	// PutLogEvents rejects events older than 14 days or more than 2 hours
	// ahead of the clock.
	tooOldAfter = 14 * 24 * time.Hour
	tooNewAfter = 2 * time.Hour
)

type inputEvent struct {
	Timestamp int64  `json:"timestamp"`
	Message   string `json:"message"`
}

type putLogEventsIn struct {
	LogGroupName  string       `json:"logGroupName"`
	LogStreamName string       `json:"logStreamName"`
	LogEvents     []inputEvent `json:"logEvents"`
	SequenceToken *string      `json:"sequenceToken"`
}

type rejectedInfo struct {
	TooNewLogEventStartIndex *int32 `json:"tooNewLogEventStartIndex,omitempty"`
	TooOldLogEventEndIndex   *int32 `json:"tooOldLogEventEndIndex,omitempty"`
	ExpiredLogEventEndIndex  *int32 `json:"expiredLogEventEndIndex,omitempty"`
}

type putLogEventsOut struct {
	NextSequenceToken     string        `json:"nextSequenceToken,omitempty"`
	RejectedLogEventsInfo *rejectedInfo `json:"rejectedLogEventsInfo,omitempty"`
}

type outputEvent struct {
	Timestamp     int64  `json:"timestamp"`
	Message       string `json:"message"`
	IngestionTime int64  `json:"ingestionTime"`
}

type getLogEventsIn struct {
	LogGroupName       *string `json:"logGroupName"`
	LogGroupIdentifier *string `json:"logGroupIdentifier"`
	LogStreamName      string  `json:"logStreamName"`
	StartTime          *int64  `json:"startTime"`
	EndTime            *int64  `json:"endTime"`
	NextToken          *string `json:"nextToken"`
	Limit              *int32  `json:"limit"`
	StartFromHead      *bool   `json:"startFromHead"`
}

type getLogEventsOut struct {
	Events            []outputEvent `json:"events"`
	NextForwardToken  string        `json:"nextForwardToken"`
	NextBackwardToken string        `json:"nextBackwardToken"`
}

type filterLogEventsIn struct {
	LogGroupName        *string  `json:"logGroupName"`
	LogGroupIdentifier  *string  `json:"logGroupIdentifier"`
	LogStreamNames      []string `json:"logStreamNames"`
	LogStreamNamePrefix *string  `json:"logStreamNamePrefix"`
	StartTime           *int64   `json:"startTime"`
	EndTime             *int64   `json:"endTime"`
	FilterPattern       *string  `json:"filterPattern"`
	NextToken           *string  `json:"nextToken"`
	Limit               *int32   `json:"limit"`
}

type filteredEvent struct {
	LogStreamName string `json:"logStreamName"`
	Timestamp     int64  `json:"timestamp"`
	Message       string `json:"message"`
	IngestionTime int64  `json:"ingestionTime"`
	EventID       string `json:"eventId"`
}

type searchedStream struct {
	LogStreamName      string `json:"logStreamName"`
	SearchedCompletely bool   `json:"searchedCompletely"`
}

type filterLogEventsOut struct {
	Events             []filteredEvent  `json:"events"`
	SearchedLogStreams []searchedStream `json:"searchedLogStreams"`
	NextToken          *string          `json:"nextToken,omitempty"`
}

func (s *Service) registerEvents() {
	protocol.Register(s.table, "PutLogEvents", s.putLogEvents)
	protocol.Register(s.table, "GetLogEvents", s.getLogEvents)
	protocol.Register(s.table, "FilterLogEvents", s.filterLogEvents)
}

func sortEvents(e []inputEvent) {
	sort.SliceStable(e, func(i, j int) bool { return e[i].Timestamp < e[j].Timestamp })
}

func (s *Service) putLogEvents(ctx context.Context, in *putLogEventsIn) (*putLogEventsOut, error) {
	n := len(in.LogEvents)
	if n < 1 || n > maxEventsPerPut {
		return nil, invalid("1 validation error detected: Value at 'logEvents' failed to satisfy constraint: Member must have length less than or equal to %d and greater than or equal to 1", maxEventsPerPut)
	}
	for i := 1; i < n; i++ {
		if in.LogEvents[i].Timestamp < in.LogEvents[i-1].Timestamp {
			return nil, invalid("Log events in a single PutLogEvents request must be in chronological order.")
		}
	}
	c := protocol.CallerFrom(ctx)
	return s.put(ctx, c.Account, c.Region, in.LogGroupName, in.LogStreamName, in.LogEvents)
}

// put stores chronologically ordered events and delivers them to the group's
// subscription filters.
func (s *Service) put(ctx context.Context, account, region, group, stream string, events []inputEvent) (*putLogEventsOut, error) {
	db, err := s.db(account)
	if err != nil {
		return nil, err
	}
	now := s.now()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	g, err := s.requireGroup(ctx, tx, region, group)
	if err != nil {
		return nil, err
	}
	var st streamRec
	if ok, err := getRec(ctx, tx, kindStream, region, group, stream, &st); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("log stream")
	}

	rej, accepted := classify(events, now, g.Retention)
	nowMs := now.UnixMilli()
	type stored struct {
		id int64
		inputEvent
	}
	var saved []stored
	for _, e := range accepted {
		res, err := tx.ExecContext(ctx, `INSERT INTO logs_events (region, grp, stream, ts, ingest, msg) VALUES (?, ?, ?, ?, ?, ?)`,
			region, group, stream, e.Timestamp, nowMs, e.Message)
		if err != nil {
			return nil, err
		}
		id, _ := res.LastInsertId()
		saved = append(saved, stored{id, e})
		st.StoredBytes += int64(len(e.Message)) + 26
		if st.First == 0 || e.Timestamp < st.First {
			st.First = e.Timestamp
		}
		if e.Timestamp > st.Last {
			st.Last = e.Timestamp
		}
	}
	if len(accepted) > 0 {
		st.LastIngest = nowMs
	}
	st.Sequence++
	if err := putRec(ctx, tx, kindStream, region, group, stream, st); err != nil {
		return nil, err
	}
	var subs []row[subscriptionRec]
	if len(saved) > 0 {
		if subs, err = listRecs[subscriptionRec](ctx, tx, kindSub, region, group); err != nil {
			return nil, err
		}
	}
	var metrics []awslocal.Metric
	if len(saved) > 0 && s.metricSink != nil {
		filters, err := listRecs[metricFilterRec](ctx, tx, kindMetric, region, group)
		if err != nil {
			return nil, err
		}
		metrics, err = filterMetrics(ctx, tx, region, group, filters, accepted, now)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	if len(metrics) > 0 {
		_ = s.metricSink.EmitMetrics(ctx, account, region, metrics...)
	}
	if len(subs) > 0 {
		delivered := make([]deliverable, len(saved))
		for i, e := range saved {
			delivered[i] = deliverable{id: e.id, ts: e.Timestamp, msg: e.Message}
		}
		s.deliver(ctx, account, region, group, stream, subs, delivered)
	}
	return &putLogEventsOut{NextSequenceToken: fmt.Sprintf("49%d%018d", st.Created, st.Sequence), RejectedLogEventsInfo: rej}, nil
}

// classify splits events into the accepted ones and the rejection info
// PutLogEvents reports. Events are in chronological order, so the too old and
// expired ones are a prefix and the too new ones a suffix.
func classify(events []inputEvent, now time.Time, retention *int32) (*rejectedInfo, []inputEvent) {
	oldCut := now.Add(-tooOldAfter).UnixMilli()
	newCut := now.Add(tooNewAfter).UnixMilli()
	var expireCut int64
	if retention != nil {
		expireCut = now.Add(-time.Duration(*retention) * 24 * time.Hour).UnixMilli()
	}
	oldEnd, expiredEnd, newStart := 0, 0, len(events)
	for i, e := range events {
		if e.Timestamp < oldCut {
			oldEnd = i + 1
			expiredEnd = i + 1
		} else if expireCut > 0 && e.Timestamp < expireCut {
			expiredEnd = i + 1
		}
	}
	for i := len(events) - 1; i >= 0 && events[i].Timestamp > newCut; i-- {
		newStart = i
	}
	accepted := events[max(oldEnd, expiredEnd):newStart]
	var info rejectedInfo
	if oldEnd > 0 {
		v := int32(oldEnd)
		info.TooOldLogEventEndIndex = &v
	}
	if expiredEnd > oldEnd {
		v := int32(expiredEnd)
		info.ExpiredLogEventEndIndex = &v
	}
	if newStart < len(events) {
		v := int32(newStart)
		info.TooNewLogEventStartIndex = &v
	}
	if info == (rejectedInfo{}) {
		return nil, accepted
	}
	return &info, accepted
}

// --- reading ---

// position is where an event sits in a stream's order: timestamp, then arrival.
type position struct{ ts, id int64 }

func (p position) String() string { return fmt.Sprintf("%d:%d", p.ts, p.id) }

func parsePosition(s string) (position, bool) {
	a, b, ok := strings.Cut(s, ":")
	if !ok {
		return position{}, false
	}
	ts, err1 := strconv.ParseInt(a, 10, 64)
	id, err2 := strconv.ParseInt(b, 10, 64)
	return position{ts, id}, err1 == nil && err2 == nil
}

type eventRow struct {
	pos    position
	stream string
	ingest int64
	msg    string
}

type eventQuery struct {
	region, group string
	streams       []string // exact names; none means any
	prefix        string
	from, to      *int64 // inclusive timestamps
	toExclusive   bool
	after, before *position
	desc          bool
	limit         int
}

func (q eventQuery) run(ctx context.Context, db *sql.DB) ([]eventRow, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT id, ts, stream, ingest, msg FROM logs_events WHERE region = ? AND grp = ?`)
	args := []any{q.region, q.group}
	if len(q.streams) > 0 {
		sb.WriteString(` AND stream IN (` + strings.TrimSuffix(strings.Repeat("?,", len(q.streams)), ",") + `)`)
		for _, n := range q.streams {
			args = append(args, n)
		}
	}
	if q.prefix != "" {
		sb.WriteString(` AND substr(stream, 1, ?) = ?`)
		args = append(args, len(q.prefix), q.prefix)
	}
	if q.from != nil {
		sb.WriteString(` AND ts >= ?`)
		args = append(args, *q.from)
	}
	if q.to != nil {
		if q.toExclusive {
			sb.WriteString(` AND ts < ?`)
		} else {
			sb.WriteString(` AND ts <= ?`)
		}
		args = append(args, *q.to)
	}
	if q.after != nil {
		sb.WriteString(` AND (ts > ? OR (ts = ? AND id > ?))`)
		args = append(args, q.after.ts, q.after.ts, q.after.id)
	}
	if q.before != nil {
		sb.WriteString(` AND (ts < ? OR (ts = ? AND id < ?))`)
		args = append(args, q.before.ts, q.before.ts, q.before.id)
	}
	if q.desc {
		sb.WriteString(` ORDER BY ts DESC, id DESC`)
	} else {
		sb.WriteString(` ORDER BY ts, id`)
	}
	if q.limit > 0 {
		sb.WriteString(` LIMIT ?`)
		args = append(args, q.limit)
	}
	rows, err := db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []eventRow
	for rows.Next() {
		var r eventRow
		if err := rows.Scan(&r.pos.id, &r.pos.ts, &r.stream, &r.ingest, &r.msg); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) getLogEvents(ctx context.Context, in *getLogEventsIn) (*getLogEventsOut, error) {
	group, err := groupFrom(in.LogGroupName, in.LogGroupIdentifier)
	if err != nil {
		return nil, err
	}
	limit := 10000
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > 10000 {
			return nil, invalid("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 10000 and greater than or equal to 1", *in.Limit)
		}
		limit = int(*in.Limit)
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireGroup(ctx, db, c.Region, group); err != nil {
		return nil, err
	}
	var st streamRec
	if ok, err := getRec(ctx, db, kindStream, c.Region, group, in.LogStreamName, &st); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("log stream")
	}

	q := eventQuery{region: c.Region, group: group, streams: []string{in.LogStreamName}, from: in.StartTime, to: in.EndTime, toExclusive: true, limit: limit}
	forward := in.StartFromHead != nil && *in.StartFromHead
	var token string
	if in.NextToken != nil && *in.NextToken != "" {
		token = *in.NextToken
		dir, posText, _ := strings.Cut(token, "/")
		pos, ok := parsePosition(posText)
		if !ok || (dir != "f" && dir != "b") {
			return nil, invalid("The specified nextToken is invalid.")
		}
		forward = dir == "f"
		if forward {
			q.after = &pos
		} else {
			q.before = &pos
		}
	}
	q.desc = !forward
	rows, err := q.run(ctx, db)
	if err != nil {
		return nil, err
	}
	if q.desc {
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}

	out := &getLogEventsOut{Events: make([]outputEvent, len(rows))}
	for i, r := range rows {
		out.Events[i] = outputEvent{Timestamp: r.pos.ts, Message: r.msg, IngestionTime: r.ingest}
	}
	// Tokens are positions: f/P reads events after P, b/P events before P.
	// With nothing new, the token you passed comes back, which is how
	// paginators know they're done.
	switch {
	case len(rows) > 0:
		out.NextForwardToken = "f/" + rows[len(rows)-1].pos.String()
		out.NextBackwardToken = "b/" + rows[0].pos.String()
	case token == "":
		out.NextForwardToken = "f/" + position{-1, 0}.String()
		out.NextBackwardToken = "b/" + position{-1, 0}.String()
	default:
		dir, posText, _ := strings.Cut(token, "/")
		pos, _ := parsePosition(posText)
		if dir == "f" {
			out.NextForwardToken = token
			out.NextBackwardToken = "b/" + position{pos.ts, pos.id + 1}.String()
		} else {
			out.NextBackwardToken = token
			out.NextForwardToken = "f/" + position{pos.ts, pos.id - 1}.String()
		}
	}
	return out, nil
}

func (s *Service) filterLogEvents(ctx context.Context, in *filterLogEventsIn) (*filterLogEventsOut, error) {
	group, err := groupFrom(in.LogGroupName, in.LogGroupIdentifier)
	if err != nil {
		return nil, err
	}
	limit := 10000
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > 10000 {
			return nil, invalid("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 10000 and greater than or equal to 1", *in.Limit)
		}
		limit = int(*in.Limit)
	}
	if len(in.LogStreamNames) > 0 && in.LogStreamNamePrefix != nil {
		return nil, invalid("logStreamNamePrefix and logStreamNames are mutually exclusive.")
	}
	pattern, err := ParsePattern(deref(in.FilterPattern))
	if err != nil {
		return nil, invalid("Invalid filter pattern: %v", err)
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireGroup(ctx, db, c.Region, group); err != nil {
		return nil, err
	}
	q := eventQuery{region: c.Region, group: group, streams: in.LogStreamNames, prefix: deref(in.LogStreamNamePrefix), from: in.StartTime, to: in.EndTime}
	if in.NextToken != nil && *in.NextToken != "" {
		pos, ok := parsePosition(*in.NextToken)
		if !ok {
			return nil, invalid("The specified nextToken is invalid.")
		}
		q.after = &pos
	}
	rows, err := q.run(ctx, db)
	if err != nil {
		return nil, err
	}
	out := &filterLogEventsOut{Events: []filteredEvent{}, SearchedLogStreams: []searchedStream{}}
	seen := map[string]bool{}
	var last position
	for _, r := range rows {
		if len(out.Events) == limit {
			next := last.String()
			out.NextToken = &next
			break
		}
		last = r.pos
		if !seen[r.stream] {
			seen[r.stream] = true
			out.SearchedLogStreams = append(out.SearchedLogStreams, searchedStream{r.stream, true})
		}
		if pattern.Match(r.msg) {
			out.Events = append(out.Events, filteredEvent{
				LogStreamName: r.stream, Timestamp: r.pos.ts, Message: r.msg, IngestionTime: r.ingest,
				EventID: fmt.Sprintf("%056d", r.pos.id),
			})
		}
	}
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

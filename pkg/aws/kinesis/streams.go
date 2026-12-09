package kinesis

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const shardLimit = 1000
const onDemandLimit = 50

type modeDetails struct{ StreamMode string }

func (m modeDetails) valid() bool {
	return m.StreamMode == "PROVISIONED" || m.StreamMode == "ON_DEMAND"
}

type createInput struct {
	StreamName        string
	ShardCount        *int
	StreamModeDetails modeDetails
	Tags              map[string]string
}

type deleteInput struct {
	streamRef
	EnforceConsumerDeletion bool
}

type updateModeInput struct {
	streamRef
	StreamModeDetails modeDetails
}

type describeInput struct {
	streamRef
	ExclusiveStartShardId string
	Limit                 *int
}

type listStreamsInput struct {
	ExclusiveStartStreamName, NextToken string
	Limit                               *int
}

type listShardsInput struct {
	streamRef
	ExclusiveStartShardId, NextToken string
	MaxResults                       *int
	StreamCreationTimestamp          *protocol.Time
	ShardFilter                      *shardFilter
}

type shardFilter struct {
	Type, ShardId string
	Timestamp     *protocol.Time
}

type streamRow struct {
	name   string
	stream stream
}

func scanStreams(ctx context.Context, tx *sql.Tx, region, after string) ([]streamRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, metadata FROM kinesis_streams WHERE (? = '' OR region = ?) AND name > ? ORDER BY name`, region, region, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var streams []streamRow
	for rows.Next() {
		var row streamRow
		var data []byte
		if err := rows.Scan(&row.name, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &row.stream); err != nil {
			return nil, err
		}
		streams = append(streams, row)
	}
	return streams, rows.Err()
}

func (s *Service) registerStreams() {
	protocol.Register(s.table, "CreateStream", s.create)
	streamOp(s, "DeleteStream", refOf[*deleteInput], false, deleteStream)
	streamOp(s, "DescribeStream", refOf[*describeInput], false, describe)
	streamOp(s, "DescribeStreamSummary", refOf[*streamRef], false, describeSummary)
	protocol.Register(s.table, "ListStreams", s.listStreams)
	protocol.Register(s.table, "ListShards", s.listShards)
	protocol.Register(s.table, "DescribeLimits", s.describeLimits)
	streamOp(s, "UpdateStreamMode", refOf[*updateModeInput], true, s.updateMode)
	streamOp(s, "IncreaseStreamRetentionPeriod", refOf[*retentionInput], true, changeRetention(true))
	streamOp(s, "DecreaseStreamRetentionPeriod", refOf[*retentionInput], true, changeRetention(false))
	streamOp(s, "StartStreamEncryption", refOf[*encryptionInput], true, s.changeEncryption(true))
	streamOp(s, "StopStreamEncryption", refOf[*encryptionInput], true, s.changeEncryption(false))
	streamOp(s, "EnableEnhancedMonitoring", refOf[*monitoringInput], true, changeMonitoring(true))
	streamOp(s, "DisableEnhancedMonitoring", refOf[*monitoringInput], true, changeMonitoring(false))
	streamOp(s, "UpdateShardCount", refOf[*scaleInput], true, s.scale)
	streamOp(s, "SplitShard", refOf[*splitInput], true, s.splitShard)
	streamOp(s, "MergeShards", refOf[*mergeInput], true, s.mergeShards)
}

func usage(rows []streamRow) (open, demand int) {
	for _, row := range rows {
		if row.stream.Mode == "ON_DEMAND" {
			demand++
		} else {
			open += row.stream.openCount()
		}
	}
	return open, demand
}

func (st *stream) openCount() int {
	count := 0
	for _, sh := range st.Shards {
		if sh.Closed == nil {
			count++
		}
	}
	return count
}

func limitExceeded(message string) error { return apiError("LimitExceededException", "%s", message) }

func (s *Service) create(ctx context.Context, in *createInput) (*empty, error) {
	l, err := (streamRef{StreamName: in.StreamName}).resolve(ctx)
	if err != nil {
		return nil, err
	}
	mode := in.StreamModeDetails
	if mode.StreamMode == "" {
		mode.StreamMode = "PROVISIONED"
	}
	if !mode.valid() {
		return nil, invalid("Invalid stream mode: %s", mode.StreamMode)
	}
	count := 4
	if mode.StreamMode == "PROVISIONED" {
		if in.ShardCount == nil || *in.ShardCount < 1 {
			return nil, invalid("ShardCount must be greater than zero for a provisioned stream.")
		}
		count = *in.ShardCount
	} else if in.ShardCount != nil {
		return nil, invalid("ShardCount must not be specified for an on-demand stream.")
	}
	if err := validateTags(nil, in.Tags); err != nil {
		return nil, err
	}
	err = s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		rows, err := scanStreams(ctx, tx, l.Region, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.name == l.Name {
				return apiError("ResourceInUseException", "Stream %s under account %s already exists.", l.Name, l.Account)
			}
		}
		open, demand := usage(rows)
		if mode.StreamMode == "PROVISIONED" && count > shardLimit-open {
			return limitExceeded("The requested shard count exceeds the shard limit.")
		}
		if mode.StreamMode == "ON_DEMAND" && demand >= onDemandLimit {
			return limitExceeded("The requested stream count exceeds the on-demand stream limit.")
		}
		now := s.now().UnixMilli()
		st := &stream{ID: uuid.NewString(), Mode: mode.StreamMode, Retention: 24, Created: now,
			Shards: initialShards(count, now), Tags: in.Tags}
		return save(ctx, tx, l, st)
	})
	return nil, err
}

func deleteStream(ctx context.Context, tx *sql.Tx, l location, st *stream, in *deleteInput) (*object, error) {
	if len(st.Consumers) > 0 && !in.EnforceConsumerDeletion {
		return nil, apiError("ResourceInUseException", "Stream %s under account %s has registered consumers.", l.Name, l.Account)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM kinesis_records WHERE stream_id=?`, st.ID); err != nil {
		return nil, err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM kinesis_streams WHERE region=? AND name=?`, l.Region, l.Name)
	return nil, err
}

func (st *stream) summary(l location) object {
	return object{"StreamName": l.Name, "StreamARN": l.arn(), "StreamStatus": "ACTIVE",
		"StreamCreationTimestamp": protocol.At(time.UnixMilli(st.Created)), "StreamModeDetails": modeDetails{st.Mode}}
}

func (st *stream) encryption() string {
	if st.Key != "" {
		return "KMS"
	}
	return "NONE"
}

func (st *stream) description(l location) object {
	v := st.summary(l)
	v["RetentionPeriodHours"] = st.Retention
	v["EncryptionType"] = st.encryption()
	if st.Key != "" {
		v["KeyId"] = st.Key
	}
	v["EnhancedMonitoring"] = []object{{"ShardLevelMetrics": stringsOrEmpty(st.Metrics)}}
	return v
}

func describeSummary(_ context.Context, _ *sql.Tx, l location, st *stream, _ *streamRef) (*object, error) {
	d := st.description(l)
	d["OpenShardCount"] = st.openCount()
	d["ConsumerCount"] = len(st.Consumers)
	return result(object{"StreamDescriptionSummary": d}), nil
}

func pageLimit(input *int, fallback, maximum int) (int, error) {
	if input == nil {
		return fallback, nil
	}
	if *input < 1 || *input > maximum {
		return 0, invalid("Limit must be between 1 and %d.", maximum)
	}
	return *input, nil
}

func shardPage(shards []shard, after string, limit int, keep func(shard) bool) ([]object, bool) {
	page := []object{}
	for _, sh := range shards {
		if sh.ID > after && keep(sh) {
			if len(page) == limit {
				return page, true
			}
			page = append(page, sh.wire())
		}
	}
	return page, false
}

func allShards(shard) bool { return true }

func describe(_ context.Context, _ *sql.Tx, l location, st *stream, in *describeInput) (*object, error) {
	limit, err := pageLimit(in.Limit, 100, 1<<31-1)
	if err != nil {
		return nil, err
	}
	if in.ExclusiveStartShardId != "" && shardIndex(st.Shards, in.ExclusiveStartShardId) < 0 {
		return nil, invalid("Invalid shard ID: %s", in.ExclusiveStartShardId)
	}
	page, more := shardPage(st.Shards, in.ExclusiveStartShardId, min(limit, 100), allShards)
	d := st.description(l)
	d["Shards"], d["HasMoreShards"] = page, more
	return result(object{"StreamDescription": d}), nil
}

func callerLocation(ctx context.Context) location {
	c := protocol.CallerFrom(ctx)
	return location{Account: c.Account, Region: c.Region}
}

func (s *Service) next(c cursor, lifetime time.Duration) string {
	c.Expires = s.now().Add(lifetime).UnixMilli()
	return encodeCursor(s.key, c)
}

func (s *Service) cursor(ctx context.Context, token, kind string) (cursor, error) {
	c, err := decodeCursor(s.key, token, kind, s.now())
	if err != nil {
		return c, err
	}
	caller := callerLocation(ctx)
	// A shard iterator can be read from another account that a stream policy
	// lets in; the edge has checked the policy before the call gets here.
	if (c.Location.Account != caller.Account && kind != "ShardIterator") || c.Location.Region != caller.Region {
		return c, invalid("Invalid %s.", kind)
	}
	return c, nil
}

func (s *Service) listStreams(ctx context.Context, in *listStreamsInput) (*object, error) {
	limit, err := pageLimit(in.Limit, 100, 1<<31-1)
	if err != nil {
		return nil, err
	}
	limit = min(limit, 100)
	c := cursor{Kind: "ListStreams", Location: callerLocation(ctx), After: in.ExclusiveStartStreamName}
	if in.NextToken != "" {
		c, err = s.cursor(ctx, in.NextToken, c.Kind)
		if err != nil {
			return nil, err
		}
	}
	var out object
	err = s.transaction(ctx, c.Location.Account, func(tx *sql.Tx) error {
		rows, err := scanStreams(ctx, tx, c.Location.Region, c.After)
		if err != nil {
			return err
		}
		more := len(rows) > limit
		names := []string{}
		summaries := []object{}
		for _, row := range rows[:min(limit, len(rows))] {
			l := c.Location
			l.Name = row.name
			names = append(names, row.name)
			summaries = append(summaries, row.stream.summary(l))
		}
		out = object{"StreamNames": names, "StreamSummaries": summaries, "HasMoreStreams": more}
		if more {
			c.After = names[len(names)-1]
			out["NextToken"] = s.next(c, pageLifetime)
		}
		return nil
	})
	return &out, err
}

func (s *Service) listShards(ctx context.Context, in *listShardsInput) (*object, error) {
	limit, err := pageLimit(in.MaxResults, 1000, 10000)
	if err != nil {
		return nil, err
	}
	c := cursor{Kind: "ListShards", After: in.ExclusiveStartShardId}
	if in.NextToken != "" {
		c, err = s.cursor(ctx, in.NextToken, c.Kind)
	} else {
		c.Location, err = in.streamRef.resolve(ctx)
	}
	if err != nil {
		return nil, err
	}
	var out object
	err = s.transaction(ctx, c.Location.Account, func(tx *sql.Tx) error {
		st, err := load(ctx, tx, c.Location)
		if err != nil {
			return err
		}
		if (c.StreamID != "" && c.StreamID != st.ID) ||
			(in.StreamCreationTimestamp != nil && in.StreamCreationTimestamp.UnixMilli() != st.Created) {
			return missing(c.Location)
		}
		c.StreamID = st.ID
		now := s.now()
		if in.NextToken == "" {
			if err := setShardFilter(&c, in.ShardFilter, now, st); err != nil {
				return err
			}
		}
		if c.After != "" && shardIndex(st.Shards, c.After) < 0 {
			return invalid("Invalid shard ID: %s", c.After)
		}
		cutoff := now.Add(-time.Duration(st.Retention) * time.Hour).UnixMilli()
		page, more := shardPage(st.Shards, c.After, limit, func(sh shard) bool {
			return (sh.Closed == nil || *sh.Closed >= cutoff) && shardMatches(sh, c)
		})
		out = object{"Shards": page}
		if more {
			c.After = page[len(page)-1]["ShardId"].(string)
			out["NextToken"] = s.next(c, pageLifetime)
		}
		return nil
	})
	return &out, err
}

func setShardFilter(c *cursor, filter *shardFilter, now time.Time, st *stream) error {
	if filter == nil {
		return nil
	}
	if c.After != "" {
		return invalid("ExclusiveStartShardId and ShardFilter cannot both be specified.")
	}
	cutoff := max(st.Created, now.Add(-time.Duration(st.Retention)*time.Hour).UnixMilli())
	c.Filter = filter.Type
	switch filter.Type {
	case "AFTER_SHARD_ID":
		if filter.ShardId == "" {
			return invalid("ShardId is required for AFTER_SHARD_ID.")
		}
		c.After = filter.ShardId
	case "AT_LATEST":
	case "AT_TRIM_HORIZON", "FROM_TRIM_HORIZON":
		c.Timestamp = &cutoff
	case "AT_TIMESTAMP", "FROM_TIMESTAMP":
		if filter.Timestamp == nil {
			return invalid("Timestamp is required for %s.", filter.Type)
		}
		ts := max(cutoff, filter.Timestamp.UnixMilli())
		c.Timestamp = &ts
	default:
		return invalid("Invalid shard filter type: %s", filter.Type)
	}
	return nil
}

func shardMatches(sh shard, c cursor) bool {
	if c.Filter == "AT_LATEST" {
		return sh.Closed == nil
	}
	if c.Timestamp == nil {
		return true
	}
	ts := *c.Timestamp
	if sh.Closed != nil && *sh.Closed <= ts {
		return false
	}
	return (c.Filter != "AT_TIMESTAMP" && c.Filter != "AT_TRIM_HORIZON") || sh.Opened <= ts
}

func (s *Service) describeLimits(ctx context.Context, _ *empty) (*object, error) {
	l := callerLocation(ctx)
	var out object
	err := s.transaction(ctx, l.Account, func(tx *sql.Tx) error {
		rows, err := scanStreams(ctx, tx, l.Region, "")
		if err != nil {
			return err
		}
		open, demand := usage(rows)
		out = object{"ShardLimit": shardLimit, "OpenShardCount": open, "OnDemandStreamCount": demand, "OnDemandStreamCountLimit": onDemandLimit}
		return nil
	})
	return &out, err
}

func (s *Service) updateMode(ctx context.Context, tx *sql.Tx, l location, st *stream, in *updateModeInput) (*object, error) {
	if !in.StreamModeDetails.valid() {
		return nil, invalid("Invalid stream mode: %s", in.StreamModeDetails.StreamMode)
	}
	if st.Mode == in.StreamModeDetails.StreamMode {
		return nil, nil
	}
	rows, err := scanStreams(ctx, tx, l.Region, "")
	if err != nil {
		return nil, err
	}
	open, demand := usage(rows)
	if in.StreamModeDetails.StreamMode == "PROVISIONED" && open+st.openCount() > shardLimit {
		return nil, limitExceeded("The requested shard count exceeds the shard limit.")
	}
	if in.StreamModeDetails.StreamMode == "ON_DEMAND" && demand >= onDemandLimit {
		return nil, limitExceeded("The requested stream count exceeds the on-demand stream limit.")
	}
	st.Mode = in.StreamModeDetails.StreamMode
	return nil, nil
}

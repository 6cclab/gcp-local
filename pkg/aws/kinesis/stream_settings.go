package kinesis

import (
	"context"
	"database/sql"
	"slices"
)

type retentionInput struct {
	streamRef
	RetentionPeriodHours int
}

func changeRetention(increase bool) streamAction[retentionInput] {
	return func(_ context.Context, _ *sql.Tx, _ location, st *stream, in *retentionInput) (*object, error) {
		hours := in.RetentionPeriodHours
		if hours < 24 || hours > 8760 {
			return nil, invalid("Retention period must be between 24 and 8760 hours.")
		}
		if (increase && hours < st.Retention) || (!increase && hours > st.Retention) {
			return nil, invalid("The requested retention period of %d hours is incompatible with the current retention period of %d hours.", hours, st.Retention)
		}
		st.Retention = hours
		return nil, nil
	}
}

type encryptionInput struct {
	streamRef
	EncryptionType, KeyId string
}

func (s *Service) changeEncryption(enable bool) streamAction[encryptionInput] {
	return func(ctx context.Context, _ *sql.Tx, l location, st *stream, in *encryptionInput) (*object, error) {
		if in.EncryptionType != "KMS" || in.KeyId == "" {
			return nil, invalid("EncryptionType must be KMS and KeyId must be specified.")
		}
		if enable {
			if err := s.checkKey(ctx, l, in.KeyId); err != nil {
				return nil, err
			}
			st.Key = in.KeyId
		} else {
			if st.Key != "" && st.Key != in.KeyId {
				return nil, invalid("The specified KMS key does not match the stream's KMS key.")
			}
			st.Key = ""
		}
		return nil, nil
	}
}

type monitoringInput struct {
	streamRef
	ShardLevelMetrics []string
}

var metricNames = []string{"IncomingBytes", "IncomingRecords", "OutgoingBytes", "OutgoingRecords",
	"WriteProvisionedThroughputExceeded", "ReadProvisionedThroughputExceeded", "IteratorAgeMilliseconds"}

func stringsOrEmpty(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func changeMonitoring(enable bool) streamAction[monitoringInput] {
	return func(_ context.Context, _ *sql.Tx, l location, st *stream, in *monitoringInput) (*object, error) {
		if len(in.ShardLevelMetrics) == 0 {
			return nil, invalid("At least one shard-level metric must be specified.")
		}
		metrics := in.ShardLevelMetrics
		if slices.Contains(metrics, "ALL") {
			metrics = metricNames
		}
		for _, name := range metrics {
			if !slices.Contains(metricNames, name) {
				return nil, invalid("Invalid shard-level metric: %s", name)
			}
		}
		current := stringsOrEmpty(st.Metrics)
		desired := []string{}
		for _, name := range metricNames {
			enabled := slices.Contains(current, name)
			if slices.Contains(metrics, name) {
				enabled = enable
			}
			if enabled {
				desired = append(desired, name)
			}
		}
		st.Metrics = desired
		return result(object{"StreamName": l.Name, "StreamARN": l.arn(), "CurrentShardLevelMetrics": current, "DesiredShardLevelMetrics": desired}), nil
	}
}

type scaleInput struct {
	streamRef
	ScalingType      string
	TargetShardCount int
}

type splitInput struct {
	streamRef
	ShardToSplit, NewStartingHashKey string
}

type mergeInput struct {
	streamRef
	ShardToMerge, AdjacentShardToMerge string
}

func checkProvisioned(st *stream) error {
	if st.Mode != "PROVISIONED" {
		return invalid("Resharding is only supported for streams in provisioned mode.")
	}
	return nil
}

func checkShardQuota(ctx context.Context, tx *sql.Tx, l location, increase int) error {
	if increase <= 0 {
		return nil
	}
	rows, err := scanStreams(ctx, tx, l.Region, "")
	if err != nil {
		return err
	}
	open, _ := usage(rows)
	if increase > shardLimit-open {
		return limitExceeded("The requested shard count exceeds the shard limit.")
	}
	return nil
}

func (s *Service) scale(ctx context.Context, tx *sql.Tx, l location, st *stream, in *scaleInput) (*object, error) {
	if err := checkProvisioned(st); err != nil {
		return nil, err
	}
	current, target := st.openCount(), in.TargetShardCount
	if in.ScalingType != "UNIFORM_SCALING" || target < 1 {
		return nil, invalid("ScalingType must be UNIFORM_SCALING and TargetShardCount must be greater than zero.")
	}
	if target > current*2 || target*2 < current {
		return nil, invalid("TargetShardCount must be between half and twice the current shard count.")
	}
	if err := checkShardQuota(ctx, tx, l, target-current); err != nil {
		return nil, err
	}
	if target != current {
		st.Shards = uniformScale(st.Shards, target, s.now().UnixMilli())
	}
	return result(object{"StreamName": l.Name, "StreamARN": l.arn(), "CurrentShardCount": current, "TargetShardCount": target}), nil
}

func (s *Service) splitShard(ctx context.Context, tx *sql.Tx, l location, st *stream, in *splitInput) (*object, error) {
	if err := checkProvisioned(st); err != nil {
		return nil, err
	}
	i := shardIndex(st.Shards, in.ShardToSplit)
	if i < 0 || st.Shards[i].Closed != nil {
		return nil, invalid("Shard %s is not an open shard.", in.ShardToSplit)
	}
	key, err := parseHash(in.NewStartingHashKey)
	if err != nil {
		return nil, err
	}
	if sh := st.Shards[i]; key.Cmp(hashInt(sh.Low)) <= 0 || key.Cmp(hashInt(sh.High)) > 0 {
		return nil, invalid("NewStartingHashKey must be within the shard's hash key range and greater than its starting hash key.")
	}
	if err := checkShardQuota(ctx, tx, l, 1); err != nil {
		return nil, err
	}
	st.Shards = split(st.Shards, i, key, s.now().UnixMilli())
	return nil, nil
}

func (s *Service) mergeShards(_ context.Context, _ *sql.Tx, _ location, st *stream, in *mergeInput) (*object, error) {
	if err := checkProvisioned(st); err != nil {
		return nil, err
	}
	a, b := shardIndex(st.Shards, in.ShardToMerge), shardIndex(st.Shards, in.AdjacentShardToMerge)
	if a < 0 || b < 0 || st.Shards[a].Closed != nil || st.Shards[b].Closed != nil {
		return nil, invalid("Both shards must be open to merge.")
	}
	if adjacent(st.Shards[b], st.Shards[a]) {
		a, b = b, a
	}
	if !adjacent(st.Shards[a], st.Shards[b]) {
		return nil, invalid("Shards %s and %s are not adjacent.", in.ShardToMerge, in.AdjacentShardToMerge)
	}
	st.Shards = merge(st.Shards, a, b, s.now().UnixMilli())
	return nil, nil
}

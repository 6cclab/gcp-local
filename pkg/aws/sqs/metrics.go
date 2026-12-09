package sqs

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

type queueMetrics struct {
	sink awslocal.MetricSink
	mu   sync.Mutex
	last time.Time
}

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metrics.sink = sink }

func (s *Service) emitCount(ctx context.Context, ref queueRef, name string, n int) {
	if n > 0 && s.metrics.sink != nil {
		_ = s.metrics.sink.EmitMetrics(ctx, ref.account, ref.region, queueMetric(ref, s.now(), name, "Count", float64(n)))
	}
}
func (s *Service) emitReceive(ctx context.Context, ref queueRef, n int) {
	if n == 0 {
		s.emitCount(ctx, ref, "NumberOfEmptyReceives", 1)
		return
	}
	s.emitCount(ctx, ref, "NumberOfMessagesReceived", n)
}

func queueMetric(ref queueRef, now time.Time, name, unit string, value float64) awslocal.Metric {
	return awslocal.Metric{Namespace: "AWS/SQS", Name: name, Unit: unit, Dimensions: map[string]string{"QueueName": ref.name}, Timestamp: now, Value: value}
}

func (s *Service) gaugeTime() (time.Time, bool) {
	if s.metrics.sink == nil {
		return time.Time{}, false
	}
	s.metrics.mu.Lock()
	defer s.metrics.mu.Unlock()
	now := s.now()
	if !s.metrics.last.IsZero() && now.Sub(s.metrics.last) < time.Minute {
		return now, false
	}
	s.metrics.last = now
	return now, true
}
func (s *Service) emitGauges(ctx context.Context, db *sql.DB, ref queueRef, now time.Time) {
	var visible, inFlight int
	var oldest sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT
		COUNT(CASE WHEN visible_at<=? THEN 1 END),
		COUNT(CASE WHEN visible_at>? AND receive_count>0 THEN 1 END),
		MIN(CASE WHEN visible_at<=? THEN sent END)
		FROM sqs_messages WHERE region=? AND queue=?`, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), ref.region, ref.name).Scan(&visible, &inFlight, &oldest)
	if err != nil {
		return
	}
	age := float64(0)
	if oldest.Valid {
		age = max(0, float64(now.UnixMilli()-oldest.Int64)/1000)
	}
	_ = s.metrics.sink.EmitMetrics(ctx, ref.account, ref.region,
		queueMetric(ref, now, "ApproximateNumberOfMessagesVisible", "Count", float64(visible)),
		queueMetric(ref, now, "ApproximateNumberOfMessagesNotVisible", "Count", float64(inFlight)),
		queueMetric(ref, now, "ApproximateAgeOfOldestMessage", "Seconds", age))
}

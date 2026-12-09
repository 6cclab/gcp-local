package lambda

import (
	"context"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }

func (s *Service) invocationMetrics(ctx context.Context, ref functionRef, start time.Time, concurrent int, failed, throttled bool) {
	if s.metricSink == nil {
		return
	}
	var out []awslocal.Metric
	dimensions := []map[string]string{{"FunctionName": ref.name}}
	if ref.qualifier != "" {
		dimensions = append(dimensions, map[string]string{"FunctionName": ref.name, "Resource": ref.name + ":" + ref.qualifier})
	}
	for _, dims := range dimensions {
		add := func(name, unit string, v float64) {
			out = append(out, awslocal.Metric{Namespace: "AWS/Lambda", Name: name, Unit: unit, Dimensions: dims, Timestamp: start, Value: v})
		}
		if throttled {
			add("Throttles", "Count", 1)
			continue
		}
		add("Invocations", "Count", 1)
		add("Duration", "Milliseconds", max(0, float64(s.opts.Now().Sub(start))/float64(time.Millisecond)))
		add("ConcurrentExecutions", "Count", float64(concurrent))
		if failed {
			add("Errors", "Count", 1)
		}
	}
	_ = s.metricSink.EmitMetrics(context.WithoutCancel(ctx), ref.account, ref.region, out...)
}

// admit applies the function's reserved concurrency across its qualifiers.
func (s *Service) admit(ref functionRef) (int, func(), error) {
	key := ref
	key.qualifier = ""
	db, err := s.store(protocol.Caller{Account: ref.account, Region: ref.region})
	if err != nil {
		return 0, nil, err
	}
	limit, err := db.get("concurrency", ref.name, "")
	if err != nil && !isMissing(err) {
		return 0, nil, err
	}
	s.concurrencyMu.Lock()
	defer s.concurrencyMu.Unlock()
	n := s.running[key]
	if limit != nil && n >= limit.integer("ReservedConcurrentExecutions") {
		return 0, nil, protocol.Errorf(429, "TooManyRequestsException", "Rate Exceeded.")
	}
	if s.running == nil {
		s.running = map[functionRef]int{}
	}
	s.running[key] = n + 1
	return n + 1, func() {
		s.concurrencyMu.Lock()
		defer s.concurrencyMu.Unlock()
		if s.running[key] == 1 {
			delete(s.running, key)
		} else {
			s.running[key]--
		}
	}, nil
}

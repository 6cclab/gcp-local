package logging

// What log-based metrics count, for Cloud Monitoring to read as time
// series.

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Sample is an entry a log-based metric counted: when, what it's about, the
// metric's labels extracted from it, and its value (1 for a counter).
type Sample struct {
	Time     time.Time
	Resource *monitoredres.MonitoredResource
	Labels   map[string]string
	Value    float64
}

var (
	extractPattern       = regexp.MustCompile(`^EXTRACT\(\s*([^,()]+?)\s*\)$`)
	regexpExtractPattern = regexp.MustCompile(`^REGEXP_EXTRACT\(\s*([^,()]+?)\s*,\s*"((?:[^"\\]|\\.)*)"\s*\)$`)
)

// extractor reads a value from an entry, as a metric's EXTRACT(field) or
// REGEXP_EXTRACT(field, "regex") says.
type extractor func(m map[string]any) (string, bool)

func parseExtractor(expr string) (extractor, error) {
	expr = strings.TrimSpace(expr)
	field := func(path string) func(map[string]any) (string, bool) {
		segs := strings.Split(strings.TrimSpace(path), ".")
		return func(m map[string]any) (string, bool) {
			var out string
			found := false
			for _, v := range lookup(m, segs) {
				walk(v, func(s string) {
					if !found {
						out, found = s, true
					}
				})
			}
			return out, found
		}
	}
	if g := extractPattern.FindStringSubmatch(expr); g != nil {
		return field(g[1]), nil
	}
	if g := regexpExtractPattern.FindStringSubmatch(expr); g != nil {
		pattern, err := strconv.Unquote(`"` + g[2] + `"`)
		if err != nil {
			return nil, fmt.Errorf("invalid string %q", g[2])
		}
		re, err := regexp.Compile(pattern)
		if err != nil || re.NumSubexp() != 1 {
			return nil, fmt.Errorf("REGEXP_EXTRACT needs a regular expression with one group, not %q", g[2])
		}
		get := field(g[1])
		return func(m map[string]any) (string, bool) {
			v, ok := get(m)
			if !ok {
				return "", false
			}
			sub := re.FindStringSubmatch(v)
			if sub == nil {
				return "", false
			}
			return sub[1], true
		}, nil
	}
	return nil, fmt.Errorf("%q isn't EXTRACT(field) or REGEXP_EXTRACT(field, \"regex\")", expr)
}

// checkExtractors validates a metric's value and label extractors.
func checkExtractors(m *loggingpb.LogMetric) error {
	if m.ValueExtractor != "" {
		if _, err := parseExtractor(m.ValueExtractor); err != nil {
			return status.Errorf(codes.InvalidArgument, "Invalid value_extractor: %s.", err)
		}
	}
	for label, expr := range m.LabelExtractors {
		if _, err := parseExtractor(expr); err != nil {
			return status.Errorf(codes.InvalidArgument, "Invalid label extractor for %s: %s.", label, err)
		}
	}
	return nil
}

// MetricSamples returns a log-based metric and what it counted in
// [start, end): each matching entry, once, with its labels and value. A
// distribution's entries without a value aren't counted, as in Cloud
// Logging.
func (s *Service) MetricSamples(project, name string, start, end time.Time) (*loggingpb.LogMetric, []Sample, error) {
	m, err := s.GetLogMetric(context.Background(), &loggingpb.GetLogMetricRequest{MetricName: metricKey(project, name)})
	if err != nil {
		return nil, nil, err
	}
	if m.Disabled {
		return m, nil, nil
	}
	var value extractor
	if m.ValueExtractor != "" {
		if value, err = parseExtractor(m.ValueExtractor); err != nil {
			return nil, nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	labels := map[string]extractor{}
	for label, expr := range m.LabelExtractors {
		if labels[label], err = parseExtractor(expr); err != nil {
			return nil, nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.parsedLocked(m.Filter)
	if err != nil {
		return nil, nil, err
	}
	db, err := s.db(project)
	if err != nil {
		return nil, nil, err
	}
	q := `SELECT ts, entry FROM logging_entries WHERE ts >= ? AND ts < ? ORDER BY ts, seq`
	args := []any{start.UnixNano(), end.UnixNano()}
	if m.BucketName != "" {
		q = `SELECT ts, entry FROM logging_entries WHERE ts >= ? AND ts < ? AND bucket = ? ORDER BY ts, seq`
		args = append(args, m.BucketName)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []Sample
	for rows.Next() {
		var ts int64
		var raw []byte
		rows.Scan(&ts, &raw)
		e := &loggingpb.LogEntry{}
		if proto.Unmarshal(raw, e) != nil {
			continue
		}
		key := e.LogName + "\x00" + e.InsertId + "\x00" + strconv.FormatInt(ts, 10)
		if seen[key] {
			continue
		}
		seen[key] = true
		em := entryMap(e)
		if f != nil && !f.match(em) {
			continue
		}
		smp := Sample{Time: time.Unix(0, ts), Resource: e.Resource, Labels: map[string]string{}, Value: 1}
		if value != nil {
			v, ok := value(em)
			n, err := strconv.ParseFloat(v, 64)
			if !ok || err != nil {
				continue
			}
			smp.Value = n
		}
		for label, ex := range labels {
			if v, ok := ex(em); ok {
				smp.Labels[label] = v
			}
		}
		out = append(out, smp)
	}
	return m, out, nil
}

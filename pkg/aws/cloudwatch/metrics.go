package cloudwatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type weighted struct{ Value, Count float64 }
type sample struct {
	Min, Max, Sum, Count float64
	Values               []weighted
	Resolution           int32
}
type storedSample struct {
	unit string
	ts   int64
	sample
}

func dimsKey(dimensions []Dimension) string {
	dims := append([]Dimension{}, dimensions...)
	slices.SortFunc(dims, func(a, b Dimension) int { return strings.Compare(a.Name, b.Name) })
	b, _ := json.Marshal(dims)
	return string(b)
}

func validNumber(v float64) bool { return math.Abs(v) <= math.Ldexp(1, 360) }

func validLabel(v string, max int) bool {
	return len(v) <= max && strings.TrimSpace(v) != "" && strings.IndexFunc(v, func(r rune) bool { return r < 32 || r > 126 }) < 0
}

func validDimensions(dims []Dimension) bool {
	seen := map[string]bool{}
	for _, d := range dims {
		if !validLabel(d.Name, 255) || strings.HasPrefix(d.Name, ":") || !validLabel(d.Value, 1024) || seen[d.Name] {
			return false
		}
		seen[d.Name] = true
	}
	return len(dims) <= 30
}

func datumSample(d MetricDatum) (sample, error) {
	out := sample{Min: math.Inf(1), Max: math.Inf(-1), Resolution: 60}
	if d.StorageResolution != nil {
		out.Resolution = *d.StorageResolution
		if out.Resolution != 1 && out.Resolution != 60 {
			return out, protocol.Invalid("StorageResolution must be 1 or 60.")
		}
	}
	if !validUnit(d.Unit) {
		return out, protocol.Invalid("Invalid unit %s.", d.Unit)
	}
	modes := 0
	if d.Value != nil {
		modes++
	}
	if len(d.Values) > 0 {
		modes++
	}
	if d.StatisticValues != nil {
		modes++
	}
	if modes != 1 || len(d.Values) > 150 || (len(d.Counts) > 0 && len(d.Counts) != len(d.Values)) {
		return out, protocol.Invalid("Specify one of Value, Values, or StatisticValues. Counts must have the same length as Values.")
	}
	if st := d.StatisticValues; st != nil {
		if st.SampleCount == nil || st.Sum == nil || st.Minimum == nil || st.Maximum == nil {
			return out, protocol.Invalid("StatisticValues requires SampleCount, Sum, Minimum, and Maximum.")
		}
		out.Min, out.Max, out.Sum, out.Count = *st.Minimum, *st.Maximum, *st.Sum, *st.SampleCount
		if !validNumber(out.Min) || !validNumber(out.Max) || !validNumber(out.Sum) || !validNumber(out.Count) || out.Count <= 0 || out.Min > out.Max {
			return out, protocol.Invalid("Invalid StatisticValues.")
		}
		if out.Min == out.Max && out.Sum == out.Min*out.Count {
			out.Values = []weighted{{out.Min, out.Count}}
		}
		return out, nil
	}
	vals := d.Values
	if d.Value != nil {
		vals = []float64{*d.Value}
	}
	for i, v := range vals {
		count := 1.0
		if len(d.Counts) > 0 {
			count = d.Counts[i]
		}
		if !validNumber(v) || !validNumber(count) || count <= 0 {
			return out, protocol.Invalid("Metric values must be finite and counts must be positive.")
		}
		out.Values = append(out.Values, weighted{v, count})
		out.Count += count
		out.Sum += v * count
		out.Min = min(out.Min, v)
		out.Max = max(out.Max, v)
	}
	return out, nil
}

var standardUnits = strings.Fields("Seconds Microseconds Milliseconds Bytes Kilobytes Megabytes Gigabytes Terabytes Bits Kilobits Megabits Gigabits Terabits Percent Count Bytes/Second Kilobytes/Second Megabytes/Second Gigabytes/Second Terabytes/Second Bits/Second Kilobits/Second Megabits/Second Gigabits/Second Terabits/Second Count/Second None")

func validUnit(unit string) bool { return unit == "" || slices.Contains(standardUnits, unit) }

func (s *Service) putMetricData(ctx context.Context, in *PutMetricDataInput) (*empty, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	err = s.writeMetrics(ctx, db, region, in)
	var e *protocol.Error
	if errors.As(err, &e) && e.Code == "ValidationError" {
		return nil, metricInputError("InvalidParameterValueException", "InvalidParameterValue", e.Message)
	}
	return nil, err
}

func (s *Service) EmitMetrics(ctx context.Context, account, region string, metrics ...awslocal.Metric) error {
	if len(metrics) == 0 {
		return nil
	}
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range metrics {
		d := MetricDatum{MetricName: m.Name, Value: ptr(m.Value), Unit: m.Unit, Timestamp: protocol.TimePtr(m.Timestamp)}
		if m.Timestamp.IsZero() {
			d.Timestamp = nil
		}
		for k, v := range m.Dimensions {
			d.Dimensions = append(d.Dimensions, Dimension{Name: k, Value: v})
		}
		if err := writeDatum(ctx, tx, region, m.Namespace, s.now(), d); err != nil {
			var invalid *protocol.Error
			if !errors.As(err, &invalid) {
				return err
			}
		}
	}
	return tx.Commit()
}

func metricInputError(code, queryCode, message string) *protocol.Error {
	return &protocol.Error{Status: 400, Code: code, QueryCode: queryCode, Message: message}
}

func entityFailure(entity *Entity) string {
	if entity == nil {
		return "InvalidEntity"
	}
	var required []string
	switch entity.KeyAttributes["Type"] {
	case "AWS::Resource", "Resource":
		required = []string{"ResourceType", "Identifier"}
	case "AWS::Service", "RemoteService":
		required = []string{"Name"}
	case "Service":
		required = []string{"Name", "Environment"}
	case "":
		return "MissingRequiredFields"
	default:
		return "InvalidTypeValue"
	}
	for _, key := range required {
		if strings.TrimSpace(entity.KeyAttributes[key]) == "" {
			return "MissingRequiredFields"
		}
	}
	for k, v := range entity.KeyAttributes {
		if k != "Type" && (!slices.Contains(required, k) || strings.TrimSpace(v) == "") {
			return "InvalidKeyAttributes"
		}
	}
	for k, v := range entity.Attributes {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return "InvalidAttributes"
		}
	}
	return ""
}

func (s *Service) writeMetrics(ctx context.Context, db *sql.DB, region string, in *PutMetricDataInput) error {
	if in.Namespace == "" {
		return metricInputError("MissingRequiredParameterException", "MissingParameter", "The parameter Namespace is required.")
	}
	// EC2 and ELB do not publish these service metrics locally. Accept
	// samples in their namespaces so local Auto Scaling alarms can use them.
	reserved := strings.HasPrefix(in.Namespace, "AWS/") && in.Namespace != "AWS/EC2" && in.Namespace != "AWS/ApplicationELB"
	if !validLabel(in.Namespace, 255) || strings.HasPrefix(in.Namespace, ":") || reserved {
		return protocol.Invalid("Invalid namespace %q.", in.Namespace)
	}
	total := len(in.MetricData)
	for _, e := range in.EntityMetricData {
		total += len(e.MetricData)
	}
	if total < 1 || total > 1000 {
		return protocol.Invalid("The request must contain between 1 and 1000 metrics.")
	}
	if len(in.EntityMetricData) > 0 && in.StrictEntityValidation == nil {
		return metricInputError("MissingRequiredParameterException", "MissingParameter", "The parameter StrictEntityValidation is required when EntityMetricData is specified.")
	}
	failure := ""
	if len(in.EntityMetricData) > 2 {
		failure = "EntitySizeTooLarge"
		if value(in.StrictEntityValidation) {
			return protocol.Invalid("%s", failure)
		}
	}
	now := s.now()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, d := range in.MetricData {
		if err := writeDatum(ctx, tx, region, in.Namespace, now, d); err != nil {
			return err
		}
	}
	for _, e := range in.EntityMetricData {
		problem := entityFailure(e.Entity)
		if value(in.StrictEntityValidation) && problem != "" {
			return protocol.Invalid("%s", problem)
		}
		if failure == "" {
			failure = problem
		}
		if problem == "" && len(in.EntityMetricData) <= 2 {
			data, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO cw_entities VALUES (?,?,?,?)`, region, in.Namespace, now.UnixMilli(), data); err != nil {
				return err
			}
		}
		for _, d := range e.MetricData {
			if err := writeDatum(ctx, tx, region, in.Namespace, now, d); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if headers, ok := ctx.Value(responseHeaders{}).(http.Header); ok && failure != "" {
		headers.Set("X-Amzn-Failure-Message", failure)
	}
	return nil
}

func writeDatum(ctx context.Context, tx executor, region, namespace string, now time.Time, d MetricDatum) error {
	if !validLabel(d.MetricName, 255) || !validDimensions(d.Dimensions) {
		return protocol.Invalid("Invalid metric name or dimensions.")
	}
	ts := now
	if d.Timestamp != nil {
		ts = d.Timestamp.Time
	}
	if ts.Before(now.Add(-14*24*time.Hour)) || ts.After(now.Add(2*time.Hour)) {
		return protocol.Invalid("The timestamp must be within the past two weeks or the next two hours.")
	}
	st, err := datumSample(d)
	if err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	unit := d.Unit
	if unit == "" {
		unit = "None"
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO cw_samples VALUES (?,?,?,?,?,?,?)`, region, namespace, d.MetricName, dimsKey(d.Dimensions), unit, ts.UnixMilli(), data)
	return err
}

func metricsList(ctx context.Context, db *sql.DB, region, namespace, name string, since time.Time) ([]Metric, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT namespace,name,dimensions FROM cw_samples
		WHERE region=? AND (?='' OR namespace=?) AND (?='' OR name=?) AND ts>=? ORDER BY namespace,name,dimensions`,
		region, namespace, namespace, name, name, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Metric
	for rows.Next() {
		var m Metric
		var dims []byte
		if err := rows.Scan(&m.Namespace, &m.MetricName, &dims); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(dims, &m.Dimensions); err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, rows.Err()
}

func (s *Service) listMetrics(ctx context.Context, in *ListMetricsInput) (*ListMetricsOutput, error) {
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	age := retention
	switch in.RecentlyActive {
	case "PT3H":
		age = 3 * time.Hour
	case "":
	default:
		return nil, protocol.Invalid("RecentlyActive must be PT3H.")
	}
	all, err := metricsList(ctx, db, region, in.Namespace, in.MetricName, s.now().Add(-age))
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(m Metric) bool {
		for _, f := range in.Dimensions {
			if !slices.ContainsFunc(m.Dimensions, func(d Dimension) bool { return d.Name == f.Name && (f.Value == "" || d.Value == f.Value) }) {
				return true
			}
		}
		return false
	})
	start, end, next, err := page(in.NextToken, 500, len(all))
	if err != nil {
		return nil, err
	}
	return &ListMetricsOutput{Metrics: all[start:end], NextToken: next}, nil
}

func readMetric(ctx context.Context, db *sql.DB, region string, m Metric, unit string, start, end time.Time, period int32) ([]storedSample, error) {
	rows, err := db.QueryContext(ctx, `SELECT unit,ts,data FROM cw_samples WHERE region=? AND namespace=? AND name=? AND dimensions=?
		AND (?='' OR unit=?) AND ts>=? AND ts<? ORDER BY ts`, region, m.Namespace, m.MetricName, dimsKey(m.Dimensions), unit, unit, start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedSample
	for rows.Next() {
		var d storedSample
		var data []byte
		if err := rows.Scan(&d.unit, &d.ts, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &d.sample); err != nil {
			return nil, err
		}
		if period >= 60 || d.Resolution == 1 {
			out = append(out, d)
		}
	}
	return out, rows.Err()
}

type bucket struct {
	ts   int64
	unit string
}
type aggregate struct {
	sample
	withoutRaw bool
}

func buckets(data []storedSample, period int32, anchor time.Time, separateUnits bool) map[bucket]aggregate {
	out := map[bucket]aggregate{}
	for _, d := range data {
		t := bucketStart(time.UnixMilli(d.ts), anchor, period).UnixMilli()
		key := bucket{ts: t}
		if separateUnits {
			key.unit = d.unit
		}
		a := out[key]
		if a.Count == 0 {
			a.Min, a.Max = d.Min, d.Max
		}
		a.Min, a.Max = min(a.Min, d.Min), max(a.Max, d.Max)
		a.Sum += d.Sum
		a.Count += d.Count
		a.withoutRaw = a.withoutRaw || len(d.Values) == 0
		a.Values = append(a.Values, d.Values...)
		out[key] = a
	}
	return out
}

func bucketStart(t, anchor time.Time, period int32) time.Time {
	width := int64(period) * 1000
	offset := (t.UnixMilli() - anchor.UnixMilli()) % width
	if offset < 0 {
		offset += width
	}
	return time.UnixMilli(t.UnixMilli() - offset)
}

func roundedStart(t time.Time, period int32) time.Time {
	step := time.Minute
	if period < 60 {
		step = time.Duration(period) * time.Second
	}
	return t.Truncate(step)
}

func (s *Service) metricCutoff(period int32) time.Time {
	if period < 60 {
		return s.now().Add(-3 * time.Hour)
	}
	return s.now().Add(-retention)
}

func percentile(stat string) (float64, bool) {
	p, err := strconv.ParseFloat(strings.TrimPrefix(stat, "p"), 64)
	return p, strings.HasPrefix(stat, "p") && err == nil && p >= 0 && p <= 100
}

func statistic(a aggregate, stat string) (float64, bool) {
	switch stat {
	case "Average":
		return a.Sum / a.Count, true
	case "Sum":
		return a.Sum, true
	case "Minimum":
		return a.Min, true
	case "Maximum":
		return a.Max, true
	case "SampleCount":
		return a.Count, true
	}
	p, ok := percentile(stat)
	if !ok || a.Min < 0 || a.withoutRaw || len(a.Values) == 0 {
		return 0, false
	}
	values := slices.Clone(a.Values)
	slices.SortFunc(values, func(a, b weighted) int {
		if a.Value < b.Value {
			return -1
		}
		if a.Value > b.Value {
			return 1
		}
		return 0
	})
	rank := p / 100 * (a.Count - 1)
	at := func(index float64) float64 {
		for _, v := range values {
			if index < v.Count {
				return v.Value
			}
			index -= v.Count
		}
		return values[len(values)-1].Value
	}
	lo, hi := at(math.Floor(rank)), at(math.Ceil(rank))
	return lo + (hi-lo)*(rank-math.Floor(rank)), true
}

func validStat(stat string) bool {
	if slices.Contains([]string{"Average", "Sum", "Minimum", "Maximum", "SampleCount"}, stat) {
		return true
	}
	_, ok := percentile(stat)
	return ok
}

func validPeriod(p int32) bool {
	return p == 1 || p == 5 || p == 10 || p == 20 || p == 30 || (p >= 60 && p%60 == 0)
}

func timeRange(start, end *protocol.Time) error {
	if start == nil || end == nil || !start.Before(end.Time) {
		return protocol.Invalid("StartTime must be before EndTime.")
	}
	return nil
}

func (s *Service) getMetricStatistics(ctx context.Context, in *GetMetricStatisticsInput) (*GetMetricStatisticsOutput, error) {
	if err := timeRange(in.StartTime, in.EndTime); err != nil {
		return nil, err
	}
	p := value(in.Period)
	if in.Namespace == "" || in.MetricName == "" || !validPeriod(p) || !validDimensions(in.Dimensions) || !validUnit(in.Unit) {
		return nil, protocol.Invalid("Invalid Namespace, MetricName, Period, or Dimensions.")
	}
	if (len(in.Statistics) == 0) == (len(in.ExtendedStatistics) == 0) || len(in.ExtendedStatistics) > 10 {
		return nil, protocol.Invalid("Specify Statistics or ExtendedStatistics.")
	}
	for _, name := range in.Statistics {
		if !slices.Contains([]string{"Average", "Sum", "Minimum", "Maximum", "SampleCount"}, name) {
			return nil, protocol.Invalid("Invalid statistic %q.", name)
		}
	}
	for _, name := range in.ExtendedStatistics {
		if _, ok := percentile(name); !ok {
			return nil, protocol.Invalid("Invalid extended statistic %q.", name)
		}
	}
	start := roundedStart(in.StartTime.Time, p)
	if math.Ceil(in.EndTime.Sub(start).Seconds()/float64(p)) > 1440 {
		return nil, protocol.Invalid("The request exceeds the limit of 1440 datapoints.")
	}
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	m := Metric{Namespace: in.Namespace, MetricName: in.MetricName, Dimensions: in.Dimensions}
	data, err := readMetric(ctx, db, region, m, in.Unit, maxTime(start, s.metricCutoff(p)), in.EndTime.Time, p)
	if err != nil {
		return nil, err
	}
	out := &GetMetricStatisticsOutput{Label: in.MetricName}
	for key, a := range buckets(data, p, start, true) {
		d := Datapoint{Timestamp: protocol.TimePtr(time.UnixMilli(key.ts)), Unit: key.unit}
		for _, stat := range in.Statistics {
			v, _ := statistic(a, stat)
			switch stat {
			case "Sum":
				d.Sum = &v
			case "Average":
				d.Average = &v
			case "SampleCount":
				d.SampleCount = &v
			case "Minimum":
				d.Minimum = &v
			case "Maximum":
				d.Maximum = &v
			}
		}
		for _, stat := range in.ExtendedStatistics {
			if v, ok := statistic(a, stat); ok {
				if d.ExtendedStatistics == nil {
					d.ExtendedStatistics = map[string]float64{}
				}
				d.ExtendedStatistics[stat] = v
			}
		}
		if len(in.Statistics) > 0 || len(d.ExtendedStatistics) > 0 {
			out.Datapoints = append(out.Datapoints, d)
		}
	}
	slices.SortFunc(out.Datapoints, func(a, b Datapoint) int {
		if cmp := a.Timestamp.Compare(b.Timestamp.Time); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Unit, b.Unit)
	})
	return out, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

package logs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type metricTransformation struct {
	MetricName      string            `json:"metricName"`
	MetricNamespace string            `json:"metricNamespace"`
	MetricValue     string            `json:"metricValue"`
	DefaultValue    *float64          `json:"defaultValue,omitempty"`
	Dimensions      map[string]string `json:"dimensions,omitempty"`
	Unit            string            `json:"unit,omitempty"`
}

type metricFilterRec struct {
	Pattern                   string                 `json:"pattern"`
	Transformations           []metricTransformation `json:"transformations"`
	Created                   int64                  `json:"created"`
	ApplyOnTransformedLogs    bool                   `json:"applyOnTransformedLogs,omitempty"`
	EmitSystemFieldDimensions []string               `json:"emitSystemFieldDimensions,omitempty"`
	FieldSelectionCriteria    string                 `json:"fieldSelectionCriteria,omitempty"`
}

type putMetricFilterIn struct {
	LogGroupName              string                 `json:"logGroupName"`
	FilterName                string                 `json:"filterName"`
	FilterPattern             string                 `json:"filterPattern"`
	MetricTransformations     []metricTransformation `json:"metricTransformations"`
	ApplyOnTransformedLogs    bool                   `json:"applyOnTransformedLogs"`
	EmitSystemFieldDimensions []string               `json:"emitSystemFieldDimensions"`
	FieldSelectionCriteria    string                 `json:"fieldSelectionCriteria"`
}

type describeMetricFiltersIn struct {
	LogGroupName     *string `json:"logGroupName"`
	FilterNamePrefix *string `json:"filterNamePrefix"`
	MetricName       *string `json:"metricName"`
	MetricNamespace  *string `json:"metricNamespace"`
	NextToken        *string `json:"nextToken"`
	Limit            *int32  `json:"limit"`
}

type metricFilter struct {
	FilterName                string                 `json:"filterName"`
	FilterPattern             string                 `json:"filterPattern"`
	MetricTransformations     []metricTransformation `json:"metricTransformations"`
	CreationTime              int64                  `json:"creationTime"`
	LogGroupName              string                 `json:"logGroupName"`
	ApplyOnTransformedLogs    bool                   `json:"applyOnTransformedLogs"`
	EmitSystemFieldDimensions []string               `json:"emitSystemFieldDimensions,omitempty"`
	FieldSelectionCriteria    string                 `json:"fieldSelectionCriteria,omitempty"`
}

type describeMetricFiltersOut struct {
	MetricFilters []metricFilter `json:"metricFilters"`
	NextToken     *string        `json:"nextToken,omitempty"`
}

type filterRefIn struct {
	LogGroupName string `json:"logGroupName"`
	FilterName   string `json:"filterName"`
}

type subscriptionRec struct {
	Pattern                string   `json:"pattern"`
	Destination            string   `json:"destination"`
	Role                   string   `json:"role,omitempty"`
	Distribution           string   `json:"distribution"`
	Created                int64    `json:"created"`
	ApplyOnTransformedLogs bool     `json:"applyOnTransformedLogs,omitempty"`
	EmitSystemFields       []string `json:"emitSystemFields,omitempty"`
	FieldSelectionCriteria string   `json:"fieldSelectionCriteria,omitempty"`
}

type putSubscriptionFilterIn struct {
	LogGroupName           string   `json:"logGroupName"`
	FilterName             string   `json:"filterName"`
	FilterPattern          string   `json:"filterPattern"`
	DestinationArn         string   `json:"destinationArn"`
	RoleArn                string   `json:"roleArn"`
	Distribution           string   `json:"distribution"`
	ApplyOnTransformedLogs bool     `json:"applyOnTransformedLogs"`
	EmitSystemFields       []string `json:"emitSystemFields"`
	FieldSelectionCriteria string   `json:"fieldSelectionCriteria"`
}

type describeSubscriptionFiltersIn struct {
	LogGroupName     string  `json:"logGroupName"`
	FilterNamePrefix *string `json:"filterNamePrefix"`
	NextToken        *string `json:"nextToken"`
	Limit            *int32  `json:"limit"`
}

type subscriptionFilter struct {
	FilterName             string   `json:"filterName"`
	LogGroupName           string   `json:"logGroupName"`
	FilterPattern          string   `json:"filterPattern"`
	DestinationArn         string   `json:"destinationArn"`
	RoleArn                string   `json:"roleArn,omitempty"`
	Distribution           string   `json:"distribution"`
	CreationTime           int64    `json:"creationTime"`
	ApplyOnTransformedLogs bool     `json:"applyOnTransformedLogs"`
	EmitSystemFields       []string `json:"emitSystemFields,omitempty"`
	FieldSelectionCriteria string   `json:"fieldSelectionCriteria,omitempty"`
}

type describeSubscriptionFiltersOut struct {
	SubscriptionFilters []subscriptionFilter `json:"subscriptionFilters"`
	NextToken           *string              `json:"nextToken,omitempty"`
}

// maxSubscriptionFilters is CloudWatch's limit per log group.
const maxSubscriptionFilters = 2

func (s *Service) registerFilters() {
	t := s.table
	protocol.Register(t, "PutMetricFilter", s.putMetricFilter)
	protocol.Register(t, "DescribeMetricFilters", s.describeMetricFilters)
	protocol.Register(t, "DeleteMetricFilter", s.deleteMetricFilter)
	protocol.Register(t, "PutSubscriptionFilter", s.putSubscriptionFilter)
	protocol.Register(t, "DescribeSubscriptionFilters", s.describeSubscriptionFilters)
	protocol.Register(t, "DeleteSubscriptionFilter", s.deleteSubscriptionFilter)
}

func (s *Service) putMetricFilter(ctx context.Context, in *putMetricFilterIn) (*empty, error) {
	if in.FilterName == "" || strings.Contains(in.FilterName, ":") {
		return nil, invalid("1 validation error detected: Value '%s' at 'filterName' failed to satisfy constraint: Member must satisfy regular expression pattern: [^:*]*", in.FilterName)
	}
	if len(in.MetricTransformations) == 0 {
		return nil, invalid("1 validation error detected: Value at 'metricTransformations' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	if _, err := ParsePattern(in.FilterPattern); err != nil {
		return nil, invalid("Invalid filter pattern: %v", err)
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
	rec := metricFilterRec{
		Pattern: in.FilterPattern, Transformations: in.MetricTransformations, Created: s.nowMillis(),
		ApplyOnTransformedLogs: in.ApplyOnTransformedLogs, EmitSystemFieldDimensions: in.EmitSystemFieldDimensions,
		FieldSelectionCriteria: in.FieldSelectionCriteria,
	}
	var old metricFilterRec
	if ok, err := getRec(ctx, tx, kindMetric, c.Region, in.LogGroupName, in.FilterName, &old); err != nil {
		return nil, err
	} else if ok {
		rec.Created = old.Created
	}
	if err := putRec(ctx, tx, kindMetric, c.Region, in.LogGroupName, in.FilterName, rec); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) describeMetricFilters(ctx context.Context, in *describeMetricFiltersIn) (*describeMetricFiltersOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 50, 50)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	parent := "*"
	if in.LogGroupName != nil {
		if _, err := s.requireGroup(ctx, db, c.Region, *in.LogGroupName); err != nil {
			return nil, err
		}
		parent = *in.LogGroupName
	}
	recs, err := listRecs[metricFilterRec](ctx, db, kindMetric, c.Region, parent)
	if err != nil {
		return nil, err
	}
	var all []metricFilter
	for _, r := range recs {
		if in.FilterNamePrefix != nil && !strings.HasPrefix(r.Name, *in.FilterNamePrefix) {
			continue
		}
		if (in.MetricName != nil || in.MetricNamespace != nil) && !hasMetric(r.V.Transformations, in.MetricName, in.MetricNamespace) {
			continue
		}
		all = append(all, metricFilter{
			FilterName: r.Name, FilterPattern: r.V.Pattern, MetricTransformations: r.V.Transformations,
			CreationTime: r.V.Created, LogGroupName: r.Parent, ApplyOnTransformedLogs: r.V.ApplyOnTransformedLogs,
			EmitSystemFieldDimensions: r.V.EmitSystemFieldDimensions, FieldSelectionCriteria: r.V.FieldSelectionCriteria,
		})
	}
	pageOut, next := slice(all, start, n)
	return &describeMetricFiltersOut{MetricFilters: pageOut, NextToken: next}, nil
}

func hasMetric(ts []metricTransformation, name, namespace *string) bool {
	for _, t := range ts {
		if (name == nil || t.MetricName == *name) && (namespace == nil || t.MetricNamespace == *namespace) {
			return true
		}
	}
	return false
}

func (s *Service) deleteMetricFilter(ctx context.Context, in *filterRefIn) (*empty, error) {
	return s.deleteFilter(ctx, kindMetric, "metric filter", in)
}

func (s *Service) deleteSubscriptionFilter(ctx context.Context, in *filterRefIn) (*empty, error) {
	return s.deleteFilter(ctx, kindSub, "subscription filter", in)
}

func (s *Service) deleteFilter(ctx context.Context, kind, what string, in *filterRefIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireGroup(ctx, db, c.Region, in.LogGroupName); err != nil {
		return nil, err
	}
	ok, err := delRec(ctx, db, kind, c.Region, in.LogGroupName, in.FilterName)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound(what)
	}
	return nil, nil
}

func (s *Service) putSubscriptionFilter(ctx context.Context, in *putSubscriptionFilterIn) (*empty, error) {
	if in.FilterName == "" || strings.Contains(in.FilterName, ":") {
		return nil, invalid("1 validation error detected: Value '%s' at 'filterName' failed to satisfy constraint: Member must satisfy regular expression pattern: [^:*]*", in.FilterName)
	}
	if _, err := ParsePattern(in.FilterPattern); err != nil {
		return nil, invalid("Invalid filter pattern: %v", err)
	}
	a, err := awslocal.ParseARN(in.DestinationArn)
	if err != nil || (a.Service != "lambda" && a.Service != "firehose" && a.Service != "kinesis" && a.Service != "logs") {
		return nil, invalid("Could not deliver to the destination %q. Use the ARN of a Lambda function, Firehose delivery stream, Kinesis stream or Logs destination.", in.DestinationArn)
	}
	dist := in.Distribution
	if dist == "" {
		dist = "ByLogStream"
	}
	if dist != "ByLogStream" && dist != "Random" {
		return nil, invalid("1 validation error detected: Value '%s' at 'distribution' failed to satisfy constraint: Member must satisfy enum value set: [Random, ByLogStream]", dist)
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
	existing, err := listRecs[subscriptionRec](ctx, tx, kindSub, c.Region, in.LogGroupName)
	if err != nil {
		return nil, err
	}
	rec := subscriptionRec{
		Pattern: in.FilterPattern, Destination: in.DestinationArn, Role: in.RoleArn, Distribution: dist, Created: s.nowMillis(),
		ApplyOnTransformedLogs: in.ApplyOnTransformedLogs, EmitSystemFields: in.EmitSystemFields, FieldSelectionCriteria: in.FieldSelectionCriteria,
	}
	replacing := false
	for _, e := range existing {
		if e.Name == in.FilterName {
			replacing = true
			rec.Created = e.V.Created
		}
	}
	if !replacing && len(existing) >= maxSubscriptionFilters {
		return nil, protocol.Errorf(400, "LimitExceededException", "Resource limit exceeded.")
	}
	if err := putRec(ctx, tx, kindSub, c.Region, in.LogGroupName, in.FilterName, rec); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) describeSubscriptionFilters(ctx context.Context, in *describeSubscriptionFiltersIn) (*describeSubscriptionFiltersOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 50, 50)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireGroup(ctx, db, c.Region, in.LogGroupName); err != nil {
		return nil, err
	}
	recs, err := listRecs[subscriptionRec](ctx, db, kindSub, c.Region, in.LogGroupName)
	if err != nil {
		return nil, err
	}
	var all []subscriptionFilter
	for _, r := range recs {
		if in.FilterNamePrefix != nil && !strings.HasPrefix(r.Name, *in.FilterNamePrefix) {
			continue
		}
		all = append(all, subscriptionFilter{
			FilterName: r.Name, LogGroupName: in.LogGroupName, FilterPattern: r.V.Pattern, DestinationArn: r.V.Destination,
			RoleArn: r.V.Role, Distribution: r.V.Distribution, CreationTime: r.V.Created,
			ApplyOnTransformedLogs: r.V.ApplyOnTransformedLogs, EmitSystemFields: r.V.EmitSystemFields, FieldSelectionCriteria: r.V.FieldSelectionCriteria,
		})
	}
	pageOut, next := slice(all, start, n)
	return &describeSubscriptionFiltersOut{SubscriptionFilters: pageOut, NextToken: next}, nil
}

// --- delivery ---

type deliverable struct {
	id  int64
	ts  int64
	msg string
}

type subscriptionPayload struct {
	MessageType         string            `json:"messageType"`
	Owner               string            `json:"owner"`
	LogGroup            string            `json:"logGroup"`
	LogStream           string            `json:"logStream"`
	SubscriptionFilters []string          `json:"subscriptionFilters"`
	LogEvents           []payloadLogEvent `json:"logEvents"`
}

type payloadLogEvent struct {
	ID        string `json:"id"`
	Timestamp int64  `json:"timestamp"`
	Message   string `json:"message"`
}

// deliver sends the events each subscription filter matches to its
// destination. Delivery is best effort: a destination that fails doesn't
// fail the PutLogEvents that stored the events, as in AWS.
func (s *Service) deliver(ctx context.Context, account, region, group, stream string, subs []row[subscriptionRec], events []deliverable) {
	if s.targets == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	for _, sub := range subs {
		pattern, err := ParsePattern(sub.V.Pattern)
		if err != nil {
			continue
		}
		var matched []payloadLogEvent
		for _, e := range events {
			if pattern.Match(e.msg) {
				matched = append(matched, payloadLogEvent{ID: fmt.Sprintf("%056d", e.id), Timestamp: e.ts, Message: e.msg})
			}
		}
		if len(matched) == 0 {
			continue
		}
		body, err := subscriptionBody(account, group, stream, sub.Name, matched)
		if err != nil {
			continue
		}
		dest, _ := awslocal.ParseARN(sub.V.Destination)
		if dest.Service == "lambda" {
			body, _ = json.Marshal(map[string]map[string]string{"awslogs": {"data": base64.StdEncoding.EncodeToString(body)}})
		}
		s.targets.Send(ctx, sub.V.Destination, awslocal.Message{Body: body, Source: groupARN(region, account, group), RoleARN: sub.V.Role})
	}
}

// subscriptionBody is the gzipped JSON CloudWatch Logs sends to a
// subscription destination. Lambda gets it base64 encoded under
// {"awslogs":{"data":...}}; Firehose and Kinesis get the gzip bytes.
func subscriptionBody(account, group, stream, filter string, events []payloadLogEvent) ([]byte, error) {
	raw, err := json.Marshal(subscriptionPayload{
		MessageType: "DATA_MESSAGE", Owner: account, LogGroup: group, LogStream: stream,
		SubscriptionFilters: []string{filter}, LogEvents: events,
	})
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

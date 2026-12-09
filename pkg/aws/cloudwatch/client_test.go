package cloudwatch_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cw "github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwt "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	logtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func open(t *testing.T) (*stack.Stack, *awstest.Stack, *awstest.Clock) {
	t.Helper()
	clock := awstest.NewClock()
	fake := containerstest.New()
	fake.Handler = func(_ containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/2015-03-31/functions/function/invocations" {
				http.NotFound(w, r)
				return
			}
			data, _ := io.ReadAll(r.Body)
			if string(data) == `"error"` {
				w.Header().Set("X-Amz-Function-Error", "Unhandled")
			}
			w.Write(data)
		})
	}
	cfg := &awslocal.Config{StateDir: t.TempDir(), DefaultRegion: awslocal.DefaultRegion}
	st := must[*stack.Stack](t)(stack.Open(cfg, stack.Options{Now: clock.Now, Runtime: fake}))
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	srv := httptest.NewServer(st.Edge)
	t.Cleanup(srv.Close)
	st.SetEndpoint(srv.URL)
	return st, &awstest.Stack{URL: srv.URL, StateDir: cfg.StateDir, Edge: st.Edge, Creds: st.Creds}, clock
}

func TestMetricClient(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	c := cw.NewFromConfig(edge.Config())
	now := clock.Now()
	ns := aws.String("Example")
	name := aws.String("Latency")
	dims := []cwt.Dimension{{Name: aws.String("Host"), Value: aws.String("local")}}
	must[*cw.PutMetricDataOutput](t)(c.PutMetricData(ctx, &cw.PutMetricDataInput{Namespace: ns, MetricData: []cwt.MetricDatum{
		{MetricName: name, Timestamp: &now, Values: []float64{1, 3}, Counts: []float64{1, 2}, Dimensions: dims, Unit: cwt.StandardUnitMilliseconds},
		{MetricName: name, Timestamp: aws.Time(now.Add(time.Minute)), Value: aws.Float64(6), Dimensions: dims, Unit: cwt.StandardUnitMilliseconds},
	}, EntityMetricData: []cwt.EntityMetricData{{Entity: &cwt.Entity{KeyAttributes: map[string]string{"Type": "Service", "Name": "api", "Environment": "test"}}, MetricData: []cwt.MetricDatum{{MetricName: aws.String("EntityMetric"), Value: aws.Float64(1)}}}}, StrictEntityValidation: aws.Bool(true)}))
	_, err := c.PutMetricData(ctx, &cw.PutMetricDataInput{Namespace: ns, MetricData: []cwt.MetricDatum{{MetricName: name, Value: aws.Float64(1), StorageResolution: aws.Int32(2)}}})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "InvalidParameterValue" {
		t.Fatalf("validation error = %v", err)
	}
	list := must[*cw.ListMetricsOutput](t)(c.ListMetrics(ctx, &cw.ListMetricsInput{Namespace: ns, Dimensions: []cwt.DimensionFilter{{Name: aws.String("Host")}}, RecentlyActive: cwt.RecentlyActivePt3h}))
	if len(list.Metrics) != 1 || aws.ToString(list.Metrics[0].MetricName) != *name {
		t.Fatalf("metrics = %+v", list.Metrics)
	}
	stat := func(statistics []cwt.Statistic, extended []string) *cw.GetMetricStatisticsOutput {
		return must[*cw.GetMetricStatisticsOutput](t)(c.GetMetricStatistics(ctx, &cw.GetMetricStatisticsInput{
			Namespace: ns, MetricName: name, Dimensions: dims, StartTime: &now, EndTime: aws.Time(now.Add(2 * time.Minute)), Period: aws.Int32(60), Statistics: statistics, ExtendedStatistics: extended,
		}))
	}
	out := stat([]cwt.Statistic{cwt.StatisticSum, cwt.StatisticSampleCount}, nil)
	if len(out.Datapoints) != 2 || aws.ToFloat64(out.Datapoints[0].Sum) != 7 || aws.ToFloat64(out.Datapoints[0].SampleCount) != 3 || !out.Datapoints[0].Timestamp.Equal(now) {
		t.Fatalf("statistics = %+v", out.Datapoints)
	}
	out = stat(nil, []string{"p50"})
	if len(out.Datapoints) != 2 || out.Datapoints[0].ExtendedStatistics["p50"] != 3 {
		t.Fatalf("percentiles = %+v", out.Datapoints)
	}
	dq := &cw.GetMetricDataInput{
		StartTime: &now, EndTime: aws.Time(now.Add(2 * time.Minute)), ScanBy: cwt.ScanByTimestampAscending, MaxDatapoints: aws.Int32(1),
		MetricDataQueries: []cwt.MetricDataQuery{
			{Id: aws.String("m1"), ReturnData: aws.Bool(false), MetricStat: &cwt.MetricStat{Metric: &cwt.Metric{Namespace: ns, MetricName: name, Dimensions: dims}, Period: aws.Int32(60), Stat: aws.String("Sum")}},
			{Id: aws.String("e"), Expression: aws.String(`SUM(SEARCH('{Example,Host} MetricName="Latency"', 'Sum', 60)) + m1`)},
		},
	}
	data := must[*cw.GetMetricDataOutput](t)(c.GetMetricData(ctx, dq))
	if len(data.MetricDataResults) != 1 || !slices.Equal(data.MetricDataResults[0].Values, []float64{14}) || data.NextToken == nil {
		t.Fatalf("metric page = %+v", data)
	}
	dq.NextToken = data.NextToken
	data = must[*cw.GetMetricDataOutput](t)(c.GetMetricData(ctx, dq))
	if len(data.MetricDataResults) != 1 || !slices.Equal(data.MetricDataResults[0].Values, []float64{12}) || data.NextToken != nil {
		t.Fatalf("next metric page = %+v", data)
	}
	clock.Advance(16 * 24 * time.Hour)
	st.Tick(ctx)
	if out := stat([]cwt.Statistic{cwt.StatisticSum}, nil); len(out.Datapoints) != 0 {
		t.Fatalf("expired datapoints = %+v", out.Datapoints)
	}
}

func TestAlarmAndCompositeClient(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	config := edge.Config()
	c, q, n := cw.NewFromConfig(config), sqs.NewFromConfig(config), sns.NewFromConfig(config)
	queue := must[*sqs.CreateQueueOutput](t)(q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("alarm-events")}))
	attr := must[*sqs.GetQueueAttributesOutput](t)(q.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: queue.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}}))
	topic := must[*sns.CreateTopicOutput](t)(n.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String("alerts")}))
	must[*sns.SubscribeOutput](t)(n.Subscribe(ctx, &sns.SubscribeInput{TopicArn: topic.TopicArn, Protocol: aws.String("sqs"), Endpoint: aws.String(attr.Attributes["QueueArn"])}))
	must[*cw.PutMetricAlarmOutput](t)(c.PutMetricAlarm(ctx, &cw.PutMetricAlarmInput{
		AlarmName: aws.String("too-high"), Namespace: aws.String("Example"), MetricName: aws.String("Pending"),
		ComparisonOperator: cwt.ComparisonOperatorGreaterThanThreshold, Period: aws.Int32(60), Statistic: cwt.StatisticMaximum, EvaluationPeriods: aws.Int32(1),
		Threshold: aws.Float64(10), AlarmActions: []string{*topic.TopicArn},
	}))
	must[*cw.PutCompositeAlarmOutput](t)(c.PutCompositeAlarm(ctx, &cw.PutCompositeAlarmInput{AlarmName: aws.String("parent"), AlarmRule: aws.String(`ALARM("too-high") AND NOT OK("too-high")`)}))
	must[*cw.PutMetricDataOutput](t)(c.PutMetricData(ctx, &cw.PutMetricDataInput{Namespace: aws.String("Example"), MetricData: []cwt.MetricDatum{{MetricName: aws.String("Pending"), Value: aws.Float64(42)}}}))
	readAlarms := func() *cw.DescribeAlarmsOutput {
		return must[*cw.DescribeAlarmsOutput](t)(c.DescribeAlarms(ctx, &cw.DescribeAlarmsInput{AlarmTypes: []cwt.AlarmType{cwt.AlarmTypeMetricAlarm, cwt.AlarmTypeCompositeAlarm}}))
	}
	before := readAlarms()
	if len(before.MetricAlarms) != 1 || before.MetricAlarms[0].StateValue != cwt.StateValueInsufficientData {
		t.Fatalf("initial alarms = %+v", before)
	}
	clock.Advance(time.Minute)
	st.Tick(ctx)
	out := readAlarms()
	if len(out.MetricAlarms) != 1 || out.MetricAlarms[0].StateValue != cwt.StateValueAlarm || len(out.CompositeAlarms) != 1 || out.CompositeAlarms[0].StateValue != cwt.StateValueAlarm {
		t.Fatalf("alarms = %+v", out)
	}
	st.Tick(ctx)
	msg := must[*sqs.ReceiveMessageOutput](t)(q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue.QueueUrl, MaxNumberOfMessages: 10}))
	if len(msg.Messages) != 1 {
		t.Fatalf("notifications = %+v", msg.Messages)
	}
	var wrapper struct{ Message string }
	if err := json.Unmarshal([]byte(*msg.Messages[0].Body), &wrapper); err != nil {
		t.Fatal(err)
	}
	var alarm struct {
		AlarmName, NewStateValue, OldStateValue string
		Trigger                                 struct {
			MetricName string
			Threshold  float64
		}
	}
	if err := json.Unmarshal([]byte(wrapper.Message), &alarm); err != nil {
		t.Fatal(err)
	}
	if alarm.AlarmName != "too-high" || alarm.NewStateValue != "ALARM" || alarm.OldStateValue != "INSUFFICIENT_DATA" || alarm.Trigger.MetricName != "Pending" || alarm.Trigger.Threshold != 10 {
		t.Fatalf("notification = %s", wrapper.Message)
	}
	history := must[*cw.DescribeAlarmHistoryOutput](t)(c.DescribeAlarmHistory(ctx, &cw.DescribeAlarmHistoryInput{AlarmName: aws.String("too-high"), HistoryItemType: cwt.HistoryItemTypeAction}))
	if len(history.AlarmHistoryItems) != 1 || !strings.Contains(aws.ToString(history.AlarmHistoryItems[0].HistorySummary), "Successfully") {
		t.Fatalf("history = %+v", history)
	}
}

func TestMetricSources(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	config := edge.Config()
	l, c, f := cloudwatchlogs.NewFromConfig(config), cw.NewFromConfig(config), lambda.NewFromConfig(config, func(o *lambda.Options) { o.RetryMaxAttempts = 1 })
	group, stream := aws.String("app"), aws.String("requests")
	must[*cloudwatchlogs.CreateLogGroupOutput](t)(l.CreateLogGroup(ctx, &cloudwatchlogs.CreateLogGroupInput{LogGroupName: group}))
	must[*cloudwatchlogs.CreateLogStreamOutput](t)(l.CreateLogStream(ctx, &cloudwatchlogs.CreateLogStreamInput{LogGroupName: group, LogStreamName: stream}))
	must[*cloudwatchlogs.PutMetricFilterOutput](t)(l.PutMetricFilter(ctx, &cloudwatchlogs.PutMetricFilterInput{
		FilterName: aws.String("errors"), LogGroupName: group, FilterPattern: aws.String(`{ $.status = "error" }`),
		MetricTransformations: []logtypes.MetricTransformation{{MetricNamespace: aws.String("Example"), MetricName: aws.String("Failures"), MetricValue: aws.String("$.count"), Dimensions: map[string]string{"Route": "$.route"}}},
	}))
	must[*cloudwatchlogs.PutLogEventsOutput](t)(l.PutLogEvents(ctx, &cloudwatchlogs.PutLogEventsInput{LogGroupName: group, LogStreamName: stream, LogEvents: []logtypes.InputLogEvent{
		{Timestamp: aws.Int64(clock.Now().UnixMilli()), Message: aws.String(`{"status":"error","count":4,"route":"/"}`)},
		{Timestamp: aws.Int64(clock.Now().UnixMilli()), Message: aws.String(`{"status":"ok","count":10,"route":"/"}`)},
	}}))
	metric := func(ns, name, dim, val string, want float64) {
		t.Helper()
		out := must[*cw.GetMetricStatisticsOutput](t)(c.GetMetricStatistics(ctx, &cw.GetMetricStatisticsInput{
			Namespace: &ns, MetricName: &name, Dimensions: []cwt.Dimension{{Name: &dim, Value: &val}}, Period: aws.Int32(60), Statistics: []cwt.Statistic{cwt.StatisticSum},
			StartTime: aws.Time(clock.Now().Add(-time.Minute)), EndTime: aws.Time(clock.Now().Add(time.Minute)),
		}))
		if len(out.Datapoints) != 1 || aws.ToFloat64(out.Datapoints[0].Sum) != want {
			t.Fatalf("%s/%s %s=%s: %+v", ns, name, dim, val, out.Datapoints)
		}
	}
	metric("Example", "Failures", "Route", "/", 4)
	must[*cloudwatchlogs.PutMetricFilterOutput](t)(l.PutMetricFilter(ctx, &cloudwatchlogs.PutMetricFilterInput{
		FilterName: aws.String("default"), LogGroupName: group, FilterPattern: aws.String("FAIL"),
		MetricTransformations: []logtypes.MetricTransformation{{MetricNamespace: aws.String("Example"), MetricName: aws.String("NoMatches"), MetricValue: aws.String("1"), DefaultValue: aws.Float64(2)}},
	}))
	for range 2 {
		must[*cloudwatchlogs.PutLogEventsOutput](t)(l.PutLogEvents(ctx, &cloudwatchlogs.PutLogEventsInput{
			LogGroupName: group, LogStreamName: stream,
			LogEvents: []logtypes.InputLogEvent{{Timestamp: aws.Int64(clock.Now().UnixMilli()), Message: aws.String("success")}},
		}))
	}
	clock.Advance(time.Minute)
	st.Tick(ctx)
	defaults := must[*cw.GetMetricStatisticsOutput](t)(c.GetMetricStatistics(ctx, &cw.GetMetricStatisticsInput{
		Namespace: aws.String("Example"), MetricName: aws.String("NoMatches"), Period: aws.Int32(60), Statistics: []cwt.Statistic{cwt.StatisticSum},
		StartTime: aws.Time(clock.Now().Add(-time.Minute)), EndTime: aws.Time(clock.Now()),
	}))
	if len(defaults.Datapoints) != 1 || aws.ToFloat64(defaults.Datapoints[0].Sum) != 2 {
		t.Fatalf("filter defaults = %+v", defaults.Datapoints)
	}
	name := aws.String("worker")
	must[*lambda.CreateFunctionOutput](t)(f.CreateFunction(ctx, &lambda.CreateFunctionInput{
		FunctionName: name, Role: aws.String("arn:aws:iam::000000000000:role/function"), PackageType: lambdatypes.PackageTypeImage, Code: &lambdatypes.FunctionCode{ImageUri: aws.String("worker:test")},
		ImageConfig: &lambdatypes.ImageConfig{Command: []string{"main.handler"}},
	}))
	must[*lambda.InvokeOutput](t)(f.Invoke(ctx, &lambda.InvokeInput{FunctionName: name, Qualifier: aws.String("$LATEST"), Payload: []byte(`"error"`)}))
	metric("AWS/Lambda", "Invocations", "FunctionName", *name, 1)
	metric("AWS/Lambda", "Errors", "FunctionName", *name, 1)
	must[*lambda.PutFunctionConcurrencyOutput](t)(f.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: name, ReservedConcurrentExecutions: aws.Int32(0)}))
	_, err := f.Invoke(ctx, &lambda.InvokeInput{FunctionName: name})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "TooManyRequestsException" {
		t.Fatalf("invoke error = %v", err)
	}
	metric("AWS/Lambda", "Throttles", "FunctionName", *name, 1)
}

func TestLegacyProtocols(t *testing.T) {
	_, edge, _ := open(t)
	send := func(contentType, target, body string) string {
		t.Helper()
		req := must[*http.Request](t)(http.NewRequestWithContext(t.Context(), http.MethodPost, edge.URL, strings.NewReader(body)))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Amz-Target", target)
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20261204/us-east-1/monitoring/aws4_request, SignedHeaders=host, Signature=test")
		res := must[*http.Response](t)(http.DefaultClient.Do(req))
		defer res.Body.Close()
		out := must[[]byte](t)(io.ReadAll(res.Body))
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", res.StatusCode, out)
		}
		return string(out)
	}
	send("application/x-amz-json-1.0", "GraniteServiceVersion20100801.PutMetricData", `{"Namespace":"Legacy","MetricData":[{"MetricName":"Counter","Value":1}]}`)
	form := url.Values{"Action": {"ListMetrics"}, "Version": {"2010-08-01"}, "Namespace": {"Legacy"}}
	res := send("application/x-www-form-urlencoded", "", form.Encode())
	if !strings.Contains(res, "<MetricName>Counter</MetricName>") {
		t.Fatalf("query response = %s", res)
	}
}

func TestQueueMetrics(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	q, c := sqs.NewFromConfig(edge.Config()), cw.NewFromConfig(edge.Config())
	name := aws.String("orders")
	queue := must[*sqs.CreateQueueOutput](t)(q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: name}))
	must[*sqs.SendMessageOutput](t)(q.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queue.QueueUrl, MessageBody: aws.String("order")}))
	start := clock.Now()
	clock.Advance(time.Minute)
	st.Tick(ctx)
	received := must[*sqs.ReceiveMessageOutput](t)(q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue.QueueUrl, VisibilityTimeout: 120}))
	if len(received.Messages) != 1 {
		t.Fatalf("receive = %+v", received.Messages)
	}
	must[*sqs.ReceiveMessageOutput](t)(q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue.QueueUrl}))
	clock.Advance(time.Minute)
	st.Tick(ctx)
	must[*sqs.DeleteMessageOutput](t)(q.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: queue.QueueUrl, ReceiptHandle: received.Messages[0].ReceiptHandle}))
	for metric, want := range map[string]float64{
		"NumberOfMessagesSent": 1, "NumberOfMessagesReceived": 1, "NumberOfMessagesDeleted": 1,
		"NumberOfEmptyReceives": 1, "ApproximateNumberOfMessagesVisible": 1,
		"ApproximateNumberOfMessagesNotVisible": 1, "ApproximateAgeOfOldestMessage": 60,
	} {
		out := must[*cw.GetMetricStatisticsOutput](t)(c.GetMetricStatistics(ctx, &cw.GetMetricStatisticsInput{
			Namespace: aws.String("AWS/SQS"), MetricName: &metric, Dimensions: []cwt.Dimension{{Name: aws.String("QueueName"), Value: name}},
			StartTime: &start, EndTime: aws.Time(clock.Now().Add(time.Minute)), Period: aws.Int32(60), Statistics: []cwt.Statistic{cwt.StatisticMaximum},
		}))
		var max float64
		for _, p := range out.Datapoints {
			if v := aws.ToFloat64(p.Maximum); v > max {
				max = v
			}
		}
		if max != want {
			t.Errorf("%s = %v, want %v", metric, max, want)
		}
	}
}

func TestDashboardValidation(t *testing.T) {
	_, edge, _ := open(t)
	ctx := t.Context()
	c := cw.NewFromConfig(edge.Config())
	name := aws.String("alarms")
	_, err := c.PutDashboard(ctx, &cw.PutDashboardInput{DashboardName: name, DashboardBody: aws.String(`{"widgets":42}`)})
	var invalid *cwt.DashboardInvalidInputError
	if !errors.As(err, &invalid) || len(invalid.DashboardValidationMessages) != 1 ||
		aws.ToString(invalid.DashboardValidationMessages[0].DataPath) != "/widgets" {
		t.Fatalf("validation = %v", err)
	}
	body := aws.String(`{"widgets":[]}`)
	must[*cw.PutDashboardOutput](t)(c.PutDashboard(ctx, &cw.PutDashboardInput{DashboardName: name, DashboardBody: body, Tags: []cwt.Tag{{Key: aws.String("Environment"), Value: aws.String("Local")}}}))
	d := must[*cw.GetDashboardOutput](t)(c.GetDashboard(ctx, &cw.GetDashboardInput{DashboardName: name}))
	if aws.ToString(d.DashboardBody) != *body {
		t.Errorf("body = %s", aws.ToString(d.DashboardBody))
	}
	tags := must[*cw.ListTagsForResourceOutput](t)(c.ListTagsForResource(ctx, &cw.ListTagsForResourceInput{ResourceARN: d.DashboardArn}))
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Value) != "Local" {
		t.Errorf("tags = %+v", tags.Tags)
	}
}

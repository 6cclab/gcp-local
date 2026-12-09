package cloudwatch_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigateway"
	cw "github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwt "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	logtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/firehose"
	fht "github.com/aws/aws-sdk-go-v2/service/firehose/types"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3t "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmt "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func TestMetricStreamToFirehose(t *testing.T) {
	st, edge, clock := open(t)
	ctx, cfg := t.Context(), edge.Config()
	s3c := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	fh := firehose.NewFromConfig(cfg)
	c := cw.NewFromConfig(cfg)
	bucket := aws.String("cloudwatch-stream-test")
	must[*s3.CreateBucketOutput](t)(s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	role := aws.String("arn:aws:iam::" + awslocal.DefaultAccount + ":role/delivery")
	delivery := must[*firehose.CreateDeliveryStreamOutput](t)(fh.CreateDeliveryStream(ctx, &firehose.CreateDeliveryStreamInput{
		DeliveryStreamName: aws.String("metrics"),
		ExtendedS3DestinationConfiguration: &fht.ExtendedS3DestinationConfiguration{
			RoleARN: role, BucketARN: aws.String("arn:aws:s3:::" + *bucket), BufferingHints: &fht.BufferingHints{IntervalInSeconds: aws.Int32(60)},
		},
	}))
	must[*cw.PutMetricStreamOutput](t)(c.PutMetricStream(ctx, &cw.PutMetricStreamInput{
		Name: aws.String("test"), FirehoseArn: delivery.DeliveryStreamARN, RoleArn: role, OutputFormat: cwt.MetricStreamOutputFormatJson,
		IncludeFilters: []cwt.MetricStreamFilter{{Namespace: aws.String("Example"), MetricNames: []string{"Kept"}}},
		StatisticsConfigurations: []cwt.MetricStreamStatisticsConfiguration{{
			IncludeMetrics:       []cwt.MetricStreamStatisticsMetric{{Namespace: aws.String("Example"), MetricName: aws.String("Kept")}},
			AdditionalStatistics: []string{"p50"},
		}},
	}))
	at := clock.Now()
	must[*cw.PutMetricDataOutput](t)(c.PutMetricData(ctx, &cw.PutMetricDataInput{Namespace: aws.String("Example"), MetricData: []cwt.MetricDatum{
		{MetricName: aws.String("Kept"), Values: []float64{1, 3}, Timestamp: &at, Unit: cwt.StandardUnitCount},
		{MetricName: aws.String("Dropped"), Value: aws.Float64(100), Timestamp: &at},
	}}))
	clock.Advance(time.Minute)
	st.Tick(ctx)
	clock.Advance(time.Minute)
	st.Tick(ctx)
	list := must[*s3.ListObjectsV2Output](t)(s3c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket}))
	if len(list.Contents) != 1 {
		t.Fatalf("objects = %+v", list.Contents)
	}
	obj := must[*s3.GetObjectOutput](t)(s3c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: list.Contents[0].Key}))
	defer obj.Body.Close()
	data := must[[]byte](t)(io.ReadAll(obj.Body))
	var point struct {
		MetricName string `json:"metric_name"`
		Stream     string `json:"metric_stream_name"`
		Timestamp  int64
		Value      map[string]float64
	}
	if err := json.Unmarshal(data, &point); err != nil {
		t.Fatalf("record = %q: %v", data, err)
	}
	if point.MetricName != "Kept" || point.Stream != "test" || point.Timestamp != at.UnixMilli() ||
		point.Value["min"] != 1 || point.Value["max"] != 3 || point.Value["count"] != 2 || point.Value["sum"] != 4 || point.Value["p50"] != 2 {
		t.Fatalf("record = %s", data)
	}
	streamNames := []string{"test"}
	must[*cw.StopMetricStreamsOutput](t)(c.StopMetricStreams(ctx, &cw.StopMetricStreamsInput{Names: streamNames}))
	streamState := func() string {
		return aws.ToString(must[*cw.GetMetricStreamOutput](t)(c.GetMetricStream(ctx, &cw.GetMetricStreamInput{Name: aws.String("test")})).State)
	}
	if streamState() != "stopped" {
		t.Fatalf("state = %s", streamState())
	}
	publish := func(value float64) {
		must[*cw.PutMetricDataOutput](t)(c.PutMetricData(ctx, &cw.PutMetricDataInput{Namespace: aws.String("Example"), MetricData: []cwt.MetricDatum{{MetricName: aws.String("Kept"), Timestamp: aws.Time(clock.Now()), Value: aws.Float64(value)}}}))
		clock.Advance(time.Minute)
		st.Tick(ctx)
	}
	publish(47)
	must[*cw.StartMetricStreamsOutput](t)(c.StartMetricStreams(ctx, &cw.StartMetricStreamsInput{Names: streamNames}))
	if streamState() != "running" {
		t.Fatalf("state = %s", streamState())
	}
	publish(23)
	clock.Advance(time.Minute)
	st.Tick(ctx)
	after := must[*s3.ListObjectsV2Output](t)(s3c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket}))
	if len(after.Contents) != 2 {
		t.Fatalf("objects after restart = %+v", after.Contents)
	}
	for _, entry := range after.Contents {
		if aws.ToString(entry.Key) == aws.ToString(list.Contents[0].Key) {
			continue
		}
		obj := must[*s3.GetObjectOutput](t)(s3c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: entry.Key}))
		defer obj.Body.Close()
		if err := json.NewDecoder(obj.Body).Decode(&point); err != nil || point.Value["sum"] != 23 {
			t.Fatalf("record after restart = %+v, %v", point, err)
		}
	}

}

func TestInsightRuleReportFromLogs(t *testing.T) {
	_, edge, clock := open(t)
	ctx, cfg := t.Context(), edge.Config()
	c := cw.NewFromConfig(cfg)
	logs := cloudwatchlogs.NewFromConfig(cfg)
	group, stream, rule := aws.String("requests"), aws.String("app"), aws.String("traffic")
	must[*cloudwatchlogs.CreateLogGroupOutput](t)(logs.CreateLogGroup(ctx, &cloudwatchlogs.CreateLogGroupInput{LogGroupName: group}))
	must[*cloudwatchlogs.CreateLogStreamOutput](t)(logs.CreateLogStream(ctx, &cloudwatchlogs.CreateLogStreamInput{LogGroupName: group, LogStreamName: stream}))
	must[*cw.PutInsightRuleOutput](t)(c.PutInsightRule(ctx, &cw.PutInsightRuleInput{RuleName: rule, RuleDefinition: aws.String(`{
		"Schema":{"Name":"CloudWatchLogRule","Version":1},"LogGroupNames":["requests"],"LogFormat":"JSON",
		"Contribution":{"Keys":["$.ip"],"ValueOf":"$.bytes","Filters":[{"Match":"$.status","GreaterThan":399}]},
		"AggregateOn":"Sum"
	}`)}))
	start := clock.Now()
	var events []logtypes.InputLogEvent
	for _, text := range []string{`{"ip":"a","bytes":4,"status":400}`, `{"ip":"a","bytes":3,"status":503}`, `{"ip":"b","bytes":6,"status":404}`, `{"ip":"c","bytes":50,"status":200}`} {
		events = append(events, logtypes.InputLogEvent{Timestamp: aws.Int64(start.UnixMilli()), Message: aws.String(text)})
	}
	must[*cloudwatchlogs.PutLogEventsOutput](t)(logs.PutLogEvents(ctx, &cloudwatchlogs.PutLogEventsInput{LogGroupName: group, LogStreamName: stream, LogEvents: events}))
	clock.Advance(time.Minute)
	report := must[*cw.GetInsightRuleReportOutput](t)(c.GetInsightRuleReport(ctx, &cw.GetInsightRuleReportInput{
		RuleName: rule, StartTime: &start, EndTime: aws.Time(clock.Now()), Period: aws.Int32(60),
		Metrics: []string{"UniqueContributors", "Sum", "Maximum", "MaxContributorValue"},
	}))
	if len(report.Contributors) != 2 || aws.ToFloat64(report.AggregateValue) != 13 ||
		len(report.MetricDatapoints) != 1 || report.Contributors[0].Keys[0] != "a" {
		t.Fatalf("report = %+v", report)
	}
	p := report.MetricDatapoints[0]
	if aws.ToFloat64(p.Sum) != 13 || aws.ToFloat64(p.Maximum) != 6 || aws.ToFloat64(p.MaxContributorValue) != 7 || aws.ToFloat64(p.UniqueContributors) != 2 {
		t.Fatalf("point = %+v", p)
	}
	math := must[*cw.GetMetricDataOutput](t)(c.GetMetricData(ctx, &cw.GetMetricDataInput{StartTime: &start, EndTime: aws.Time(clock.Now()),
		MetricDataQueries: []cwt.MetricDataQuery{{Id: aws.String("total"), Expression: aws.String(`INSIGHT_RULE_METRIC("traffic", "Sum")`)}}}))
	if len(math.MetricDataResults) != 1 || len(math.MetricDataResults[0].Values) != 1 || math.MetricDataResults[0].Values[0] != 13 {
		t.Fatalf("metric math = %+v", math.MetricDataResults)
	}
}

func TestTrainedAnomalyAlarm(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	c := cw.NewFromConfig(edge.Config())
	ns, name, stat := aws.String("Example"), aws.String("Traffic"), aws.String("Average")
	alarm := aws.String("anomaly")
	must[*cw.PutAnomalyDetectorOutput](t)(c.PutAnomalyDetector(ctx, &cw.PutAnomalyDetectorInput{Namespace: ns, MetricName: name, Stat: stat}))
	must[*cw.PutMetricAlarmOutput](t)(c.PutMetricAlarm(ctx, &cw.PutMetricAlarmInput{
		AlarmName: alarm, ComparisonOperator: cwt.ComparisonOperatorLessThanLowerOrGreaterThanUpperThreshold,
		EvaluationPeriods: aws.Int32(1), ThresholdMetricId: aws.String("band"),
		Metrics: []cwt.MetricDataQuery{
			{Id: aws.String("m1"), ReturnData: aws.Bool(true), MetricStat: &cwt.MetricStat{
				Metric: &cwt.Metric{Namespace: ns, MetricName: name}, Period: aws.Int32(60), Stat: stat,
			}},
			{Id: aws.String("band"), ReturnData: aws.Bool(true), Expression: aws.String("ANOMALY_DETECTION_BAND(m1, 2)")},
		},
	}))
	put := func(value float64) {
		t.Helper()
		must[*cw.PutMetricDataOutput](t)(c.PutMetricData(ctx, &cw.PutMetricDataInput{Namespace: ns,
			MetricData: []cwt.MetricDatum{{MetricName: name, Value: aws.Float64(value), Timestamp: aws.Time(clock.Now())}}}))
		clock.Advance(time.Minute)
		st.Tick(ctx)
	}
	state := func() cwt.StateValue {
		t.Helper()
		out := must[*cw.DescribeAlarmsOutput](t)(c.DescribeAlarms(ctx, &cw.DescribeAlarmsInput{AlarmNames: []string{*alarm}}))
		return out.MetricAlarms[0].StateValue
	}
	put(21)
	if got := state(); got != cwt.StateValueInsufficientData {
		t.Fatalf("initial state = %s", got)
	}
	for i := 0; i < 60; i++ {
		put(19 + float64(i%3))
	}
	detectors := must[*cw.DescribeAnomalyDetectorsOutput](t)(c.DescribeAnomalyDetectors(ctx, &cw.DescribeAnomalyDetectorsInput{}))
	if len(detectors.AnomalyDetectors) != 1 || detectors.AnomalyDetectors[0].StateValue != cwt.AnomalyDetectorStateValueTrained {
		t.Fatalf("detectors = %+v", detectors.AnomalyDetectors)
	}
	if got := state(); got != cwt.StateValueOk {
		t.Fatalf("trained state = %s", got)
	}
	put(100)
	if got := state(); got != cwt.StateValueAlarm {
		t.Fatalf("spike state = %s", got)
	}
}

func TestCompositeSuppressionAndSSMActions(t *testing.T) {
	st, edge, clock := open(t)
	ctx, cfg := t.Context(), edge.Config()
	c := cw.NewFromConfig(cfg)
	ssmc := ssm.NewFromConfig(cfg)
	opsARN := "arn:aws:ssm:us-east-1:" + awslocal.DefaultAccount + ":opsitem:2"
	must[*cw.PutMetricAlarmOutput](t)(c.PutMetricAlarm(ctx, &cw.PutMetricAlarmInput{
		AlarmName: aws.String("suppressor"), Namespace: aws.String("Example"), MetricName: aws.String("Maintenance"),
		Period: aws.Int32(60), EvaluationPeriods: aws.Int32(1), Threshold: aws.Float64(0),
		ComparisonOperator: cwt.ComparisonOperatorGreaterThanThreshold, Statistic: cwt.StatisticMaximum,
		AlarmActions: []string{opsARN},
	}))
	must[*cw.PutCompositeAlarmOutput](t)(c.PutCompositeAlarm(ctx, &cw.PutCompositeAlarmInput{
		AlarmName: aws.String("composite"), AlarmRule: aws.String("TRUE"), ActionsSuppressor: aws.String("suppressor"),
		ActionsSuppressorWaitPeriod: aws.Int32(30), ActionsSuppressorExtensionPeriod: aws.Int32(120),
		AlarmActions: []string{opsARN},
	}))
	put := func(value float64) {
		must[*cw.PutMetricDataOutput](t)(c.PutMetricData(ctx, &cw.PutMetricDataInput{
			Namespace: aws.String("Example"), MetricData: []cwt.MetricDatum{{MetricName: aws.String("Maintenance"), Timestamp: aws.Time(clock.Now()), Value: aws.Float64(value)}},
		}))
		clock.Advance(time.Minute)
		st.Tick(ctx)
	}
	items := func() []ssmt.OpsItemSummary {
		return must[*ssm.DescribeOpsItemsOutput](t)(ssmc.DescribeOpsItems(ctx, &ssm.DescribeOpsItemsInput{})).OpsItemSummaries
	}
	put(1)
	out := must[*cw.DescribeAlarmsOutput](t)(c.DescribeAlarms(ctx, &cw.DescribeAlarmsInput{AlarmNames: []string{"composite"}, AlarmTypes: []cwt.AlarmType{cwt.AlarmTypeCompositeAlarm}}))
	if len(out.CompositeAlarms) != 1 || out.CompositeAlarms[0].ActionsSuppressedBy != cwt.ActionsSuppressedByAlarm {
		t.Fatalf("alarms = %+v", out)
	}
	got := items()
	if len(got) != 1 || !strings.Contains(aws.ToString(got[0].Title), "'suppressor'") {
		t.Fatalf("OpsItems during suppression = %+v", got)
	}
	item := must[*ssm.GetOpsItemOutput](t)(ssmc.GetOpsItem(ctx, &ssm.GetOpsItemInput{OpsItemId: got[0].OpsItemId}))
	if item.OpsItem == nil || aws.ToString(item.OpsItem.Severity) != "2" {
		t.Fatalf("OpsItem = %+v", item)
	}
	history := must[*cw.DescribeAlarmHistoryOutput](t)(c.DescribeAlarmHistory(ctx, &cw.DescribeAlarmHistoryInput{AlarmName: aws.String("composite"), HistoryItemType: cwt.HistoryItemTypeAction, AlarmTypes: []cwt.AlarmType{cwt.AlarmTypeCompositeAlarm}}))
	if len(history.AlarmHistoryItems) != 1 || !strings.Contains(aws.ToString(history.AlarmHistoryItems[0].HistorySummary), "suppressed") {
		t.Fatalf("history = %+v", history)
	}
	put(0)
	if got := items(); len(got) != 1 {
		t.Fatalf("OpsItems during extension = %+v", got)
	}
	clock.Advance(2 * time.Minute)
	st.Tick(ctx)
	if got := items(); len(got) != 2 {
		t.Fatalf("OpsItems after extension = %+v", got)
	}
}

func TestAlarmRunsSSMAutomationAndRecordsIncident(t *testing.T) {
	st, edge, _ := open(t)
	ctx, cfg := t.Context(), edge.Config()
	ssmc := ssm.NewFromConfig(cfg)
	c := cw.NewFromConfig(cfg)
	book := aws.String("WriteAlarmParameter")
	must[*ssm.CreateDocumentOutput](t)(ssmc.CreateDocument(ctx, &ssm.CreateDocumentInput{
		Name: book, DocumentType: ssmt.DocumentTypeAutomation, DocumentFormat: ssmt.DocumentFormatJson,
		Content: aws.String(`{"schemaVersion":"0.3","mainSteps":[{"name":"write","action":"aws:executeAwsApi",
			"inputs":{"Service":"ssm","Api":"PutParameter","Name":"/alarm/executed","Value":"yes","Type":"String"}}]}`),
	}))
	incidentARN := "arn:aws:ssm-incidents::" + awslocal.DefaultAccount + ":responseplan/test"
	must[*cw.PutMetricAlarmOutput](t)(c.PutMetricAlarm(ctx, &cw.PutMetricAlarmInput{
		AlarmName: aws.String("ssm-actions"), Namespace: aws.String("Example"), MetricName: aws.String("Traffic"),
		Period: aws.Int32(60), EvaluationPeriods: aws.Int32(1), Threshold: aws.Float64(0),
		ComparisonOperator: cwt.ComparisonOperatorGreaterThanThreshold, Statistic: cwt.StatisticMaximum,
		AlarmActions: []string{incidentARN, "arn:aws:ssm:us-east-1:" + awslocal.DefaultAccount + ":automation-definition/" + *book + ":$DEFAULT"},
	}))
	must[*cw.SetAlarmStateOutput](t)(c.SetAlarmState(ctx, &cw.SetAlarmStateInput{AlarmName: aws.String("ssm-actions"), StateValue: cwt.StateValueAlarm, StateReason: aws.String("test")}))
	// Systems Manager runs Automation steps in the background: wait for the
	// run the alarm started to finish (the timeout is only a backstop).
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		runs := must[*ssm.DescribeAutomationExecutionsOutput](t)(ssmc.DescribeAutomationExecutions(ctx, &ssm.DescribeAutomationExecutionsInput{}))
		if len(runs.AutomationExecutionMetadataList) == 1 {
			run := runs.AutomationExecutionMetadataList[0]
			if run.AutomationExecutionStatus == ssmt.AutomationExecutionStatusFailed {
				t.Fatalf("automation failed: %s", aws.ToString(run.FailureMessage))
			}
			if run.AutomationExecutionStatus == ssmt.AutomationExecutionStatusSuccess {
				break
			}
		}
		if wait.Err() != nil {
			t.Fatalf("automation runs = %+v", runs.AutomationExecutionMetadataList)
		}
		runtime.Gosched()
	}
	value := must[*ssm.GetParameterOutput](t)(ssmc.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/alarm/executed")}))
	if aws.ToString(value.Parameter.Value) != "yes" {
		t.Fatalf("parameter = %+v", value)
	}
	var incidents []awslocal.OutboxMessage
	for _, box := range st.Outboxes() {
		incidents = append(incidents, must[[]awslocal.OutboxMessage](t)(box.Messages(ctx, awslocal.DefaultAccount, awslocal.DefaultRegion, awslocal.MessageFilter{To: incidentARN}))...)
	}
	if len(incidents) != 1 || incidents[0].Kind != "Incident" {
		t.Fatalf("incidents = %+v", incidents)
	}
}

func TestSNSAndAPIGatewayPublishMetrics(t *testing.T) {
	_, edge, clock := open(t)
	ctx, cfg := t.Context(), edge.Config()
	snsc := sns.NewFromConfig(cfg)
	gateway := apigateway.NewFromConfig(cfg)
	c := cw.NewFromConfig(cfg)
	topic := must[*sns.CreateTopicOutput](t)(snsc.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String("traffic")}))
	must[*sns.PublishOutput](t)(snsc.Publish(ctx, &sns.PublishInput{TopicArn: topic.TopicArn, Message: aws.String("hello")}))
	api := must[*apigateway.ImportRestApiOutput](t)(gateway.ImportRestApi(ctx, &apigateway.ImportRestApiInput{Body: []byte(`{
		"swagger":"2.0","info":{"title":"requests","version":"1"},"paths":{"/test":{"get":{"responses":{"200":{"description":"OK"}},
		"x-amazon-apigateway-integration":{"type":"mock","requestTemplates":{"application/json":"{\"statusCode\":200}"},
		"responses":{"default":{"statusCode":"200"}}}}}}}`)}))
	must[*apigateway.CreateDeploymentOutput](t)(gateway.CreateDeployment(ctx, &apigateway.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("test")}))
	for path, code := range map[string]int{"test": 200, "missing": 403} {
		req := must[*http.Request](t)(http.NewRequestWithContext(ctx, "GET", edge.URL+"/_aws-local/execute-api/"+*api.Id+"/test/"+path, nil))
		res := must[*http.Response](t)(http.DefaultClient.Do(req))
		res.Body.Close()
		if res.StatusCode != code {
			t.Fatalf("GET %s: %d", path, res.StatusCode)
		}
	}
	start := clock.Now()
	clock.Advance(time.Minute)
	for _, metric := range []struct {
		ns, name, dim, key string
		sum                float64
	}{
		{"AWS/SNS", "NumberOfMessagesPublished", "TopicName", "traffic", 1},
		{"AWS/ApiGateway", "Count", "ApiName", "requests", 2},
		{"AWS/ApiGateway", "4XXError", "ApiName", "requests", 1},
		{"AWS/ApiGateway", "5XXError", "ApiName", "requests", 0},
	} {
		points := must[*cw.GetMetricStatisticsOutput](t)(c.GetMetricStatistics(ctx, &cw.GetMetricStatisticsInput{
			Namespace: aws.String(metric.ns), MetricName: aws.String(metric.name), StartTime: &start, EndTime: aws.Time(clock.Now()), Period: aws.Int32(60),
			Statistics: []cwt.Statistic{cwt.StatisticSum}, Dimensions: []cwt.Dimension{{Name: aws.String(metric.dim), Value: aws.String(metric.key)}},
		}))
		if len(points.Datapoints) != 1 || aws.ToFloat64(points.Datapoints[0].Sum) != metric.sum {
			t.Errorf("%s %s = %+v", metric.ns, metric.name, points.Datapoints)
		}
	}
}

func TestS3AndKinesisServiceMetrics(t *testing.T) {
	st, edge, clock := open(t)
	ctx, cfg := t.Context(), edge.Config()
	s3c := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	kin := kinesis.NewFromConfig(cfg)
	c := cw.NewFromConfig(cfg)
	bucket := aws.String("request-metrics")
	stream := aws.String("stream-metrics")
	must[*s3.CreateBucketOutput](t)(s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	must[*s3.PutBucketMetricsConfigurationOutput](t)(s3c.PutBucketMetricsConfiguration(ctx, &s3.PutBucketMetricsConfigurationInput{
		Bucket: bucket, Id: aws.String("prefix"), MetricsConfiguration: &s3t.MetricsConfiguration{
			Id: aws.String("prefix"), Filter: &s3t.MetricsFilterMemberPrefix{Value: "keep/"},
		},
	}))
	must[*kinesis.CreateStreamOutput](t)(kin.CreateStream(ctx, &kinesis.CreateStreamInput{StreamName: stream, ShardCount: aws.Int32(1)}))
	clock.Advance(time.Minute)
	st.Tick(ctx)
	start := clock.Now()
	for _, key := range []string{"keep/one", "skip/two"} {
		must[*s3.PutObjectOutput](t)(s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String(key), Body: strings.NewReader("sample")}))
	}
	must[*kinesis.PutRecordOutput](t)(kin.PutRecord(ctx, &kinesis.PutRecordInput{StreamName: stream, PartitionKey: aws.String("key"), Data: []byte("sample")}))
	clock.Advance(time.Minute)
	for _, metric := range []struct {
		ns, name string
		dims     []cwt.Dimension
		sum      float64
	}{
		{"AWS/S3", "PutRequests", []cwt.Dimension{{Name: aws.String("BucketName"), Value: bucket}, {Name: aws.String("FilterId"), Value: aws.String("prefix")}}, 1},
		{"AWS/Kinesis", "IncomingRecords", []cwt.Dimension{{Name: aws.String("StreamName"), Value: stream}}, 1},
		{"AWS/Kinesis", "IncomingBytes", []cwt.Dimension{{Name: aws.String("StreamName"), Value: stream}}, 6},
	} {
		out := must[*cw.GetMetricStatisticsOutput](t)(c.GetMetricStatistics(ctx, &cw.GetMetricStatisticsInput{
			Namespace: aws.String(metric.ns), MetricName: aws.String(metric.name), StartTime: &start, EndTime: aws.Time(clock.Now()), Period: aws.Int32(60),
			Dimensions: metric.dims, Statistics: []cwt.Statistic{cwt.StatisticSum},
		}))
		if len(out.Datapoints) != 1 || aws.ToFloat64(out.Datapoints[0].Sum) != metric.sum {
			t.Errorf("%s %s = %+v", metric.ns, metric.name, out.Datapoints)
		}
	}
}

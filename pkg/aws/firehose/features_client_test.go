package firehose_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	fh "github.com/aws/aws-sdk-go-v2/service/firehose"
	"github.com/aws/aws-sdk-go-v2/service/firehose/types"
	"github.com/parquet-go/parquet-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func processor(kind types.ProcessorType, params ...types.ProcessorParameter) types.Processor {
	return types.Processor{Type: kind, Parameters: params}
}

func param(name types.ProcessorParameterName, value string) types.ProcessorParameter {
	return types.ProcessorParameter{ParameterName: name, ParameterValue: aws.String(value)}
}

func partitioned(prefix string, processors ...types.Processor) *types.ExtendedS3DestinationConfiguration {
	cfg := s3Config(prefix, 5, 60)
	cfg.ErrorOutputPrefix = aws.String("errors/!{firehose:error-output-type}/")
	cfg.DynamicPartitioningConfiguration = &types.DynamicPartitioningConfiguration{Enabled: aws.Bool(true)}
	cfg.ProcessingConfiguration = &types.ProcessingConfiguration{Enabled: aws.Bool(true), Processors: processors}
	return cfg
}

func keysOf(objects []object) []string {
	var keys []string
	for _, o := range objects {
		keys = append(keys, o.key[:strings.LastIndex(o.key, "/")+1]+"|"+string(o.body))
	}
	sort.Strings(keys)
	return keys
}

func TestDynamicPartitioningWithJQ(t *testing.T) {
	e := start(t)
	e.SetObjectWriter(e.s3)
	ctx := t.Context()
	e.create(t, "events", partitioned("customers/!{partitionKeyFromQuery:customer}/!{timestamp:yyyy-MM-dd}/",
		processor(types.ProcessorTypeRecordDeAggregation, param(types.ProcessorParameterNameSubRecordType, "JSON")),
		processor(types.ProcessorTypeMetadataExtraction,
			param(types.ProcessorParameterNameMetadataExtractionQuery, "{customer: .customer_id}"),
			param(types.ProcessorParameterNameJsonParsingEngine, "JQ-1.6")),
		processor(types.ProcessorTypeAppendDelimiterToRecord, param(types.ProcessorParameterNameDelimiter, `\n`)),
	))
	e.record(t, "events", `{"customer_id":"a","n":1}{"customer_id":"b","n":2}`)
	e.record(t, "events", `{"customer_id":"a","n":3}`)
	e.record(t, "events", `{"n":4}`)
	e.record(t, "events", `not json`)

	e.clock.Advance(time.Minute)
	e.Tick(ctx)
	got := keysOf(e.s3.take())
	want := []string{
		"customers/a/2026-12-04/|{\"customer_id\":\"a\",\"n\":1}\n{\"customer_id\":\"a\",\"n\":3}\n",
		"customers/b/2026-12-04/|{\"customer_id\":\"b\",\"n\":2}\n",
		"errors/processing-failed/2026/12/04/12/|{\"attemptsMade\":1",
	}
	if len(got) != len(want) {
		t.Fatalf("objects = %q", got)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("object %d = %q, want prefix %q", i, got[i], want[i])
		}
	}
	// Both failed records are in the one error object, with their error codes.
	if !strings.Contains(got[2], "DynamicPartitioning.MetadataExtractionFailed") || !strings.Contains(got[2], "DynamicPartitioning.DeAggregationFailed") || strings.Count(got[2], "attemptsMade") != 2 {
		t.Errorf("error object = %q", got[2])
	}
}

func TestDynamicPartitioningWithLambdaKeys(t *testing.T) {
	e := start(t)
	e.SetObjectWriter(e.s3)
	ctx := t.Context()
	const functionARN = "arn:aws:lambda:us-east-1:000000000000:function:route"
	targets := awslocal.NewTargets()
	targets.Register("lambda", fakeLambda(func(_ context.Context, _ string, payload []byte) ([]byte, error) {
		var event struct {
			Records []struct {
				RecordID string `json:"recordId"`
				Data     []byte `json:"data"`
			} `json:"records"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil, err
		}
		var out []map[string]any
		for _, r := range event.Records {
			region := "us"
			if strings.Contains(string(r.Data), "eu") {
				region = "eu"
			}
			out = append(out, map[string]any{"recordId": r.RecordID, "result": "Ok", "data": r.Data,
				"metadata": map[string]any{"partitionKeys": map[string]string{"region": region}}})
		}
		return json.Marshal(map[string]any{"records": out})
	}))
	e.SetTargets(targets)
	e.create(t, "events", partitioned("by-region/!{partitionKeyFromLambda:region}/",
		processor(types.ProcessorTypeLambda, param(types.ProcessorParameterNameLambdaArn, functionARN),
			param(types.ProcessorParameterNameBufferIntervalInSeconds, "10")),
	))
	e.record(t, "events", "from eu 1\n")
	e.record(t, "events", "from us\n")
	e.record(t, "events", "from eu 2\n")
	e.clock.Advance(time.Minute)
	e.Tick(ctx)
	got := keysOf(e.s3.take())
	want := []string{"by-region/eu/|from eu 1\nfrom eu 2\n", "by-region/us/|from us\n"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("objects = %q, want %q", got, want)
	}
}

func readParquet(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	file, err := parquet.OpenFile(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a Parquet file: %v", err)
	}
	reader := parquet.NewGenericReader[map[string]any](file, file.Schema())
	defer reader.Close()
	rows := make([]map[string]any, file.NumRows())
	for i := range rows {
		rows[i] = map[string]any{}
	}
	n, err := reader.Read(rows)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	return rows[:n]
}

func TestFormatConversionToParquet(t *testing.T) {
	for _, compression := range []types.ParquetCompression{types.ParquetCompressionSnappy, types.ParquetCompressionGzip, types.ParquetCompressionUncompressed} {
		t.Run(string(compression), func(t *testing.T) {
			e := start(t)
			e.SetObjectWriter(e.s3)
			cfg := s3Config("parquet/", 5, 60)
			cfg.ErrorOutputPrefix = aws.String("errors/!{firehose:error-output-type}/")
			cfg.DataFormatConversionConfiguration = &types.DataFormatConversionConfiguration{
				Enabled: aws.Bool(true),
				SchemaConfiguration: &types.SchemaConfiguration{
					DatabaseName: aws.String("db"), TableName: aws.String("events"), RoleARN: cfg.RoleARN,
				},
				InputFormatConfiguration:  &types.InputFormatConfiguration{Deserializer: &types.Deserializer{OpenXJsonSerDe: &types.OpenXJsonSerDe{}}},
				OutputFormatConfiguration: &types.OutputFormatConfiguration{Serializer: &types.Serializer{ParquetSerDe: &types.ParquetSerDe{Compression: compression}}},
			}
			e.create(t, "events", cfg)
			e.record(t, "events", `{"ID":1,"Name":"a","Price":1.5,"OK":true}`+"\n"+`{"ID":2,"Name":"b","Price":2,"OK":false}`)
			e.record(t, "events", `{"ID":3,"Name":"c","Price":3.25,"OK":true}`)
			e.record(t, "events", `not json`)
			e.clock.Advance(time.Minute)
			e.Tick(t.Context())
			var parquetBody []byte
			var failedBody string
			for _, o := range e.s3.take() {
				switch {
				case strings.HasSuffix(o.key, ".parquet") && strings.HasPrefix(o.key, "parquet/"):
					parquetBody = o.body
				case strings.HasPrefix(o.key, "errors/format-conversion-failed/"):
					failedBody = string(o.body)
				default:
					t.Errorf("unexpected object %s", o.key)
				}
			}
			rows := readParquet(t, parquetBody)
			if len(rows) != 3 {
				t.Fatalf("rows = %v", rows)
			}
			// OpenX lower-cases keys, as Hive does.
			first := rows[0]
			if first["id"] != int64(1) || first["name"] != "a" || first["price"] != 1.5 || first["ok"] != true {
				t.Errorf("first row = %v", first)
			}
			if rows[2]["id"] != int64(3) || rows[2]["price"] != 3.25 {
				t.Errorf("last row = %v", rows[2])
			}
			if !strings.Contains(failedBody, "DataFormatConversion.ParseError") {
				t.Errorf("failed records = %q", failedBody)
			}
		})
	}
}

func TestFormatConversionToOrcIsNotWritten(t *testing.T) {
	e := start(t)
	e.SetObjectWriter(e.s3)
	cfg := s3Config("orc/", 5, 60)
	cfg.DataFormatConversionConfiguration = &types.DataFormatConversionConfiguration{
		Enabled:                   aws.Bool(true),
		InputFormatConfiguration:  &types.InputFormatConfiguration{Deserializer: &types.Deserializer{HiveJsonSerDe: &types.HiveJsonSerDe{}}},
		OutputFormatConfiguration: &types.OutputFormatConfiguration{Serializer: &types.Serializer{OrcSerDe: &types.OrcSerDe{}}},
	}
	e.create(t, "events", cfg)
	e.record(t, "events", `{"a":1}`)
	e.clock.Advance(time.Minute)
	e.Tick(t.Context())
	if got := e.s3.take(); len(got) != 0 {
		t.Fatalf("ORC delivery wrote %d objects", len(got))
	}
	d, err := e.c.DescribeDeliveryStream(t.Context(), &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
	if err != nil || d.DeliveryStreamDescription.FailureDescription == nil || !strings.Contains(aws.ToString(d.DeliveryStreamDescription.FailureDescription.Details), "can't write ORC") {
		t.Errorf("failure = %+v, %v", d.DeliveryStreamDescription.FailureDescription, err)
	}
}

type fakeKeys struct {
	mu     sync.Mutex
	errors map[string]error
	used   []string
}

func (f *fakeKeys) CheckKey(_ context.Context, _, _, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.errors[key]
}

func (f *fakeKeys) UseKey(ctx context.Context, account, region, key, action string) error {
	f.mu.Lock()
	f.used = append(f.used, action+" "+key)
	f.mu.Unlock()
	return f.CheckKey(ctx, account, region, key)
}

func TestStreamEncryption(t *testing.T) {
	const good = "arn:aws:kms:us-east-1:000000000000:key/good"
	const disabled = "arn:aws:kms:us-east-1:000000000000:key/disabled"
	const missing = "arn:aws:kms:us-east-1:000000000000:key/missing"
	e := start(t)
	keys := &fakeKeys{errors: map[string]error{
		disabled: protocol.Errorf(400, "DisabledException", "%s is disabled.", disabled),
		missing:  protocol.Errorf(400, "NotFoundException", "Key '%s' does not exist", missing),
	}}
	e.SetKeyService(keys)
	ctx := t.Context()
	e.create(t, "events", s3Config("logs/", 5, 60))
	status := func() types.DeliveryStreamEncryptionConfiguration {
		d, err := e.c.DescribeDeliveryStream(ctx, &fh.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")})
		if err != nil {
			t.Fatal(err)
		}
		return *d.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration
	}
	start := func(arn string) {
		t.Helper()
		_, err := e.c.StartDeliveryStreamEncryption(ctx, &fh.StartDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events"),
			DeliveryStreamEncryptionConfigurationInput: &types.DeliveryStreamEncryptionConfigurationInput{KeyType: types.KeyTypeCustomerManagedCmk, KeyARN: aws.String(arn)}})
		if err != nil {
			t.Fatal(err)
		}
	}

	// A usable key: ENABLING, then ENABLED a second later.
	start(good)
	if s := status(); s.Status != types.DeliveryStreamEncryptionStatusEnabling || aws.ToString(s.KeyARN) != good {
		t.Errorf("after start = %+v", s)
	}
	e.Tick(ctx)
	if s := status(); s.Status != types.DeliveryStreamEncryptionStatusEnabling {
		t.Errorf("before the delay = %+v", s)
	}
	e.clock.Advance(time.Second)
	e.Tick(ctx)
	if s := status(); s.Status != types.DeliveryStreamEncryptionStatusEnabled || s.FailureDescription != nil {
		t.Errorf("after the delay = %+v", s)
	}
	if len(keys.used) == 0 || keys.used[0] != "kms:CreateGrant "+good {
		t.Errorf("key uses = %v", keys.used)
	}
	if out, err := e.c.PutRecord(ctx, &fh.PutRecordInput{DeliveryStreamName: aws.String("events"), Record: &types.Record{Data: []byte("x")}}); err != nil || !aws.ToBool(out.Encrypted) {
		t.Errorf("put on an encrypted stream: %+v, %v", out, err)
	}

	// The key is disabled later: puts fail the way AWS reports a KMS problem.
	keys.mu.Lock()
	keys.errors[good] = keys.errors[disabled]
	keys.mu.Unlock()
	if _, err := e.c.PutRecord(ctx, &fh.PutRecordInput{DeliveryStreamName: aws.String("events"), Record: &types.Record{Data: []byte("x")}}); code(err) != "InvalidKMSResourceException" {
		t.Errorf("put with a disabled key: %v", err)
	}

	// A disabled key, and a key that doesn't exist, fail enabling.
	for arn, want := range map[string]types.DeliveryStreamFailureType{disabled: types.DeliveryStreamFailureTypeDisabledKmsKey, missing: types.DeliveryStreamFailureTypeKmsKeyNotFound} {
		start(arn)
		e.clock.Advance(time.Second)
		e.Tick(ctx)
		if s := status(); s.Status != types.DeliveryStreamEncryptionStatusEnablingFailed || s.FailureDescription == nil || s.FailureDescription.Type != want {
			t.Errorf("key %s: %+v", arn, s)
		}
	}

	// Stop, then the AWS-owned key needs no check.
	if _, err := e.c.StopDeliveryStreamEncryption(ctx, &fh.StopDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.StartDeliveryStreamEncryption(ctx, &fh.StartDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events"),
		DeliveryStreamEncryptionConfigurationInput: &types.DeliveryStreamEncryptionConfigurationInput{KeyType: types.KeyTypeAwsOwnedCmk}}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Second)
	e.Tick(ctx)
	if s := status(); s.Status != types.DeliveryStreamEncryptionStatusEnabled {
		t.Errorf("AWS-owned key = %+v", s)
	}
	if _, err := e.c.StartDeliveryStreamEncryption(ctx, &fh.StartDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events"),
		DeliveryStreamEncryptionConfigurationInput: &types.DeliveryStreamEncryptionConfigurationInput{KeyType: types.KeyTypeCustomerManagedCmk}}); code(err) != "InvalidArgumentException" {
		t.Errorf("a customer key without a KeyARN: %v", err)
	}
}

func TestSplunkIndexerAcknowledgment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		acksOn   int // the poll that reports the ack; 0 never acks
		wantFail bool
	}{{"acked on the second poll", 2, false}, {"never acked", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := start(t)
			e.SetObjectWriter(e.s3)
			var mu sync.Mutex
			var posts, polls int
			var channels []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				channels = append(channels, r.Header.Get("X-Splunk-Request-Channel"))
				switch r.URL.Path {
				case "/services/collector/event":
					posts++
					fmt.Fprint(w, `{"text":"Success","code":0,"ackId":7}`)
				case "/services/collector/ack":
					polls++
					var body struct{ Acks []int64 }
					data, _ := io.ReadAll(r.Body)
					if json.Unmarshal(data, &body) != nil || len(body.Acks) != 1 || body.Acks[0] != 7 || r.URL.Query().Get("channel") != channels[len(channels)-1] {
						t.Errorf("ack poll = %s %s", r.URL, data)
					}
					fmt.Fprintf(w, `{"acks":{"7":%t}}`, tc.acksOn != 0 && polls >= tc.acksOn)
				default:
					t.Errorf("HEC path %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			if _, err := e.c.CreateDeliveryStream(t.Context(), &fh.CreateDeliveryStreamInput{
				DeliveryStreamName: aws.String("events"),
				SplunkDestinationConfiguration: &types.SplunkDestinationConfiguration{
					HECEndpoint: aws.String(srv.URL), HECEndpointType: types.HECEndpointTypeEvent, HECToken: aws.String("t"),
					HECAcknowledgmentTimeoutInSeconds: aws.Int32(180),
					RetryOptions:                      &types.SplunkRetryOptions{DurationInSeconds: aws.Int32(0)},
					S3Configuration:                   backupConfig(), S3BackupMode: types.SplunkS3BackupModeAllEvents,
				},
			}); err != nil {
				t.Fatal(err)
			}
			e.record(t, "events", `{"event":"x"}`)
			e.clock.Advance(time.Minute)
			e.Tick(t.Context())
			mu.Lock()
			if posts != 1 || polls != 0 {
				t.Fatalf("after sending: %d posts, %d polls", posts, polls)
			}
			mu.Unlock()
			if got := e.s3.take(); len(got) != 0 {
				t.Fatalf("backed up before the ack: %+v", got)
			}
			if tc.acksOn != 0 {
				e.Tick(t.Context())
				e.Tick(t.Context())
				mu.Lock()
				defer mu.Unlock()
				got := e.s3.take()
				if polls != 2 || posts != 1 || len(got) != 1 || strings.Contains(got[0].key, "splunk-failed") {
					t.Fatalf("%d polls, %d posts, backup %+v", polls, posts, got)
				}
				return
			}
			e.clock.Advance(179 * time.Second)
			e.Tick(t.Context())
			if got := e.s3.take(); len(got) != 0 {
				t.Fatalf("gave up before the timeout: %+v", got)
			}
			e.clock.Advance(time.Second)
			e.Tick(t.Context())
			got := e.s3.take()
			if len(got) == 0 || !strings.HasPrefix(got[0].key, "splunk-failed/") || !strings.Contains(string(got[0].body), "didn't acknowledge the batch within 180 seconds") {
				t.Fatalf("after the timeout: %+v", got)
			}
		})
	}
}

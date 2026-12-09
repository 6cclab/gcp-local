package firehose_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	fh "github.com/aws/aws-sdk-go-v2/service/firehose"
	"github.com/aws/aws-sdk-go-v2/service/firehose/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func backupConfig() *types.S3DestinationConfiguration {
	return &types.S3DestinationConfiguration{
		BucketARN: aws.String("arn:aws:s3:::archive"),
		RoleARN:   aws.String("arn:aws:iam::000000000000:role/firehose"),
	}
}

func TestClientHTTPEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name         string
		gzip, reject bool
	}{{"success", false, false}, {"gzip-all-data", true, false}, {"retry-backup", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := start(t)
			e.SetObjectWriter(e.s3)
			ctx := t.Context()
			var mu sync.Mutex
			var ids []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/ingest" || r.Header.Get("X-Amz-Firehose-Access-Key") != "local-key" {
					t.Errorf("unexpected request %v %v %v", r.Method, r.URL, r.Header)
				}
				var reader io.Reader = r.Body
				if tc.gzip {
					if r.Header.Get("Content-Encoding") != "gzip" {
						t.Error("missing gzip content encoding")
					}
					z, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					defer z.Close()
					reader = z
				}
				var body struct {
					RequestID string                  `json:"requestId"`
					Timestamp int64                   `json:"timestamp"`
					Records   []struct{ Data []byte } `json:"records"`
				}
				err := json.NewDecoder(reader).Decode(&body)
				if err != nil || body.RequestID == "" || body.RequestID != r.Header.Get("X-Amz-Firehose-Request-Id") ||
					body.Timestamp != time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC).UnixMilli() ||
					len(body.Records) != 2 || string(body.Records[0].Data) != "one" || string(body.Records[1].Data) != "two" {
					t.Errorf("request body = %+v, err %v", body, err)
				}
				mu.Lock()
				ids = append(ids, body.RequestID)
				mu.Unlock()
				if tc.reject {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"requestId":%q,"timestamp":1234}`, body.RequestID)
			}))
			defer srv.Close()

			cfg := &types.HttpEndpointDestinationConfiguration{
				EndpointConfiguration: &types.HttpEndpointConfiguration{Url: aws.String(srv.URL + "/ingest"), AccessKey: aws.String("local-key")},
				S3Configuration:       backupConfig(),
				BufferingHints:        &types.HttpEndpointBufferingHints{SizeInMBs: aws.Int32(1), IntervalInSeconds: aws.Int32(60)},
				RetryOptions:          &types.HttpEndpointRetryOptions{DurationInSeconds: aws.Int32(2)},
			}
			if tc.gzip {
				cfg.RequestConfiguration = &types.HttpEndpointRequestConfiguration{ContentEncoding: types.ContentEncodingGzip}
				cfg.S3BackupMode = types.HttpEndpointS3BackupModeAllData
			}
			if _, err := e.c.CreateDeliveryStream(ctx, &fh.CreateDeliveryStreamInput{
				DeliveryStreamName: aws.String("events"), HttpEndpointDestinationConfiguration: cfg,
			}); err != nil {
				t.Fatal(err)
			}
			e.record(t, "events", "one")
			e.record(t, "events", "two")
			e.clock.Advance(59 * time.Second)
			e.Tick(ctx)
			mu.Lock()
			if len(ids) != 0 {
				t.Errorf("delivery before the buffering interval: %v", ids)
			}
			mu.Unlock()
			e.clock.Advance(time.Second)
			e.Tick(ctx)
			got := e.s3.take()
			if tc.gzip {
				if len(got) != 1 || string(got[0].body) != "onetwo" {
					t.Fatalf("all-data backup = %+v", got)
				}
			} else if len(got) != 0 {
				t.Fatalf("unexpected backup = %+v", got)
			}
			attempts := 1
			if tc.reject {
				e.Tick(ctx)
				e.clock.Advance(time.Second)
				e.Tick(ctx)
				if got := e.s3.take(); len(got) != 0 {
					t.Fatalf("backup before retries expired: %+v", got)
				}
				e.clock.Advance(time.Second)
				e.Tick(ctx)
				got := e.s3.take()
				if len(got) != 1 || !strings.HasPrefix(got[0].key, "http-endpoint-failed/") ||
					!strings.Contains(string(got[0].body), `"rawData":"b25l"`) || !strings.Contains(string(got[0].body), `"rawData":"dHdv"`) {
					t.Fatalf("failed backup = %+v", got)
				}
				attempts++
			}
			e.Tick(ctx)
			mu.Lock()
			defer mu.Unlock()
			if len(ids) != attempts || ids[0] != ids[len(ids)-1] {
				t.Errorf("attempt IDs = %v, want %d attempts with the same ID", ids, attempts)
			}
		})
	}
}

func TestClientSplunkDelivery(t *testing.T) {
	for _, kind := range []types.HECEndpointType{types.HECEndpointTypeRaw, types.HECEndpointTypeEvent} {
		t.Run(string(kind), func(t *testing.T) {
			e := start(t)
			e.SetObjectWriter(e.s3)
			body := "record"
			if kind == types.HECEndpointTypeEvent {
				body = `{"event":"record"}`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != body || r.URL.Path != "/services/collector/"+strings.ToLower(string(kind)) ||
					r.Header.Get("Authorization") != "Splunk local-token" ||
					(kind == types.HECEndpointTypeRaw && r.Header.Get("X-Splunk-Request-Channel") == "") {
					t.Errorf("HEC request = %s %v %q %v", r.URL, r.Header, data, err)
				}
				fmt.Fprint(w, `{"text":"Success","code":0}`)
			}))
			defer srv.Close()
			if _, err := e.c.CreateDeliveryStream(t.Context(), &fh.CreateDeliveryStreamInput{
				DeliveryStreamName: aws.String("events"),
				SplunkDestinationConfiguration: &types.SplunkDestinationConfiguration{
					HECEndpoint: aws.String(srv.URL), HECEndpointType: kind, HECToken: aws.String("local-token"),
					S3Configuration: backupConfig(), S3BackupMode: types.SplunkS3BackupModeAllEvents,
				},
			}); err != nil {
				t.Fatal(err)
			}
			e.record(t, "events", body)
			e.clock.Advance(5 * time.Minute)
			e.Tick(t.Context())
			if got := e.s3.take(); len(got) != 1 || string(got[0].body) != body || strings.Contains(got[0].key, "splunk-failed") {
				t.Fatalf("HEC backup = %+v", got)
			}
		})
	}
}

type fakeLambda func(context.Context, string, []byte) ([]byte, error)

func (f fakeLambda) Receive(context.Context, string, awslocal.Message) error {
	return fmt.Errorf("expected a synchronous invocation")
}

func (f fakeLambda) InvokeTarget(ctx context.Context, arn string, payload []byte) ([]byte, error) {
	return f(ctx, arn, payload)
}

func TestClientLambdaTransformation(t *testing.T) {
	e := start(t)
	e.SetObjectWriter(e.s3)
	ctx := t.Context()
	const functionARN = "arn:aws:lambda:us-east-1:000000000000:function:transform"
	var invocations int
	var ids []string
	targets := awslocal.NewTargets()
	targets.Register("lambda", fakeLambda(func(_ context.Context, arn string, payload []byte) ([]byte, error) {
		invocations++
		var event struct {
			InvocationID, DeliveryStreamArn, Region string
			Records                                 []struct {
				RecordID                    string
				ApproximateArrivalTimestamp int64
				Data                        []byte
			}
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil, err
		}
		if arn != functionARN || event.InvocationID == "" || event.DeliveryStreamArn != streamARN || event.Region != "us-east-1" || len(event.Records) != 3 {
			t.Errorf("Lambda invocation = %s %+v", arn, event)
		}
		results := map[string]string{"keep": "Ok", "drop": "Dropped", "fail": "ProcessingFailed"}
		var records []map[string]any
		for i, record := range event.Records {
			if record.RecordID != ids[i] || record.ApproximateArrivalTimestamp != e.clock.Now().Add(-10*time.Second).UnixMilli() {
				t.Errorf("Lambda record = %+v", record)
			}
			records = append(records, map[string]any{"recordId": record.RecordID, "result": results[string(record.Data)], "data": []byte("changed")})
		}
		return json.Marshal(map[string]any{"records": records})
	}))
	e.SetTargets(targets)
	cfg := s3Config("ok/", 5, 60)
	cfg.ProcessingConfiguration = &types.ProcessingConfiguration{
		Enabled: aws.Bool(true), Processors: []types.Processor{{Type: types.ProcessorTypeLambda,
			Parameters: []types.ProcessorParameter{
				{ParameterName: types.ProcessorParameterNameLambdaArn, ParameterValue: aws.String(functionARN)},
				{ParameterName: types.ProcessorParameterNameBufferIntervalInSeconds, ParameterValue: aws.String("10")},
				{ParameterName: types.ProcessorParameterNameBufferSizeInMb, ParameterValue: aws.String("0.2")},
			},
		}},
	}
	e.create(t, "events", cfg)
	for _, value := range []string{"keep", "drop", "fail"} {
		out, err := e.c.PutRecord(ctx, &fh.PutRecordInput{DeliveryStreamName: aws.String("events"), Record: &types.Record{Data: []byte(value)}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, aws.ToString(out.RecordId))
	}
	e.clock.Advance(9 * time.Second)
	e.Tick(ctx)
	if invocations != 0 {
		t.Fatal("processor invoked before its buffering deadline")
	}
	e.clock.Advance(time.Second)
	e.Tick(ctx)
	if got := e.s3.take(); invocations != 1 || len(got) != 1 ||
		!strings.HasPrefix(got[0].key, "processing-failed/") || !strings.Contains(string(got[0].body), `"rawData":"ZmFpbA=="`) {
		t.Fatalf("processing calls = %d, failures = %+v", invocations, got)
	}
	e.clock.Advance(50 * time.Second)
	e.Tick(ctx)
	if got := e.s3.take(); invocations != 1 || len(got) != 1 || !strings.HasPrefix(got[0].key, "ok/") || string(got[0].body) != "changed" {
		t.Fatalf("processing calls = %d, delivered = %+v", invocations, got)
	}
}

func TestClientRedshiftStaging(t *testing.T) {
	e := start(t)
	e.SetObjectWriter(e.s3)
	backup := backupConfig()
	backup.BufferingHints = &types.BufferingHints{SizeInMBs: aws.Int32(1), IntervalInSeconds: aws.Int32(60)}
	if _, err := e.c.CreateDeliveryStream(t.Context(), &fh.CreateDeliveryStreamInput{
		DeliveryStreamName: aws.String("events"),
		RedshiftDestinationConfiguration: &types.RedshiftDestinationConfiguration{
			ClusterJDBCURL: aws.String("jdbc:redshift://redshift.local:5439/events"),
			CopyCommand:    &types.CopyCommand{DataTableName: aws.String("events")},
			RoleARN:        backup.RoleARN, S3Configuration: backup,
			Username: aws.String("user"), Password: aws.String("password"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	e.record(t, "events", "staged\n")
	e.clock.Advance(time.Minute)
	e.Tick(t.Context())
	if got := e.s3.take(); len(got) != 1 || got[0].bucket != "archive" || string(got[0].body) != "staged\n" {
		t.Fatalf("Redshift staging = %+v", got)
	}
}

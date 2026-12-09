package lambda

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"hash/crc32"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/google/uuid"
)

func TestRuntimeImage(t *testing.T) {
	for runtime, want := range map[string]string{
		"python3.13": "python:3.13", "nodejs22.x": "nodejs:22", "java21": "java:21", "ruby3.3": "ruby:3.3", "dotnet8": "dotnet:8",
		"provided.al2023": "provided:al2023", "java8.al2": "java:8.al2", "java17.al2023": "java:17.al2023",
	} {
		if got, err := runtimeImage(runtime); err != nil || got != "public.ecr.aws/lambda/"+want {
			t.Errorf("%s = %q, %v", runtime, got, err)
		}
	}
	if _, err := runtimeImage("python3.999"); err == nil || protocol.AsError(err).Code != "InvalidParameterValueException" {
		t.Fatalf("unknown runtime: %v", err)
	}
}

func TestFunctionReference(t *testing.T) {
	c := protocol.Caller{Account: "123456789012", Region: "eu-west-1"}
	arn := "arn:aws:lambda:eu-west-1:123456789012:function:worker:live"
	for _, input := range []struct{ name, qualifier string }{
		{"worker:live", ""}, {"worker", "live"}, {"123456789012:function:worker:live", ""}, {arn, "live"},
	} {
		ref, err := resolve(c, input.name, input.qualifier)
		if err != nil || ref.arn() != arn {
			t.Errorf("resolve %v: %v, %v", input, ref, err)
		}
	}
	for _, name := range []string{"../worker", "worker:foo:bar", "arn:aws:sns:eu-west-1:123456789012:function:worker"} {
		if _, err := resolve(c, name, ""); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if _, err := resolve(c, "worker:live", "other"); err == nil {
		t.Error("accepted conflicting qualifiers")
	}
}

// The size cap is checked against entries' headers. archive/zip refuses to
// read past an entry's declared size, so a lying header can't write more.
func TestExtractZipStopsAtDeclaredSize(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1<<20)
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	file, err := z.CreateRaw(&zip.FileHeader{Name: "big", Method: zip.Store,
		CompressedSize64: uint64(len(data)), UncompressedSize64: 10, CRC32: crc32.ChecksumIEEE(data)})
	if err != nil {
		t.Fatal(err)
	}
	file.Write(data)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := extractZip(dir, buf.Bytes()); err == nil {
		t.Fatal("accepted an entry larger than its header")
	}
	if info, err := os.Stat(filepath.Join(dir, "big")); err == nil && info.Size() > 11 {
		t.Errorf("wrote %d bytes of an entry declared as 10", info.Size())
	}
}

func TestExtractZipRefusesEscapes(t *testing.T) {
	for _, spec := range []struct {
		name string
		mode fs.FileMode
	}{
		{"../escaped", 0644}, {"/escaped", 0644}, {"a/../escaped", 0644}, {"a\\..\\escape", 0644}, {"link", fs.ModeSymlink | 0777},
	} {
		t.Run(spec.name, func(t *testing.T) {
			var buf bytes.Buffer
			z := zip.NewWriter(&buf)
			header := &zip.FileHeader{Name: spec.name}
			header.SetMode(spec.mode)
			file, err := z.CreateHeader(header)
			if err != nil {
				t.Fatal(err)
			}
			file.Write([]byte("outside"))
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := extractZip(dir, buf.Bytes()); err == nil {
				t.Fatalf("accepted %q", spec.name)
			}
			if _, err := os.Lstat(filepath.Join(dir, "escaped")); !os.IsNotExist(err) {
				t.Fatalf("unsafe file exists: %v", err)
			}
		})
	}
}

func TestEventBuilders(t *testing.T) {
	event := sqsEvent("arn:aws:sqs:us-east-1:123456789012:queue", "us-east-1", []sqs.QueueMessage{{
		MessageID: "id", ReceiptHandle: "receipt", Body: "hello", MD5OfBody: "md5",
		Attributes:        map[string]string{"ApproximateReceiveCount": "1"},
		MessageAttributes: map[string]sqs.Attr{"example": {DataType: "String", StringValue: "message"}},
	}})
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	const expected = `{"Records":[{"attributes":{"ApproximateReceiveCount":"1"},"awsRegion":"us-east-1","body":"hello","eventSource":"aws:sqs","eventSourceARN":"arn:aws:sqs:us-east-1:123456789012:queue","md5OfBody":"md5","messageAttributes":{"example":{"binaryListValues":[],"dataType":"String","stringListValues":[],"stringValue":"message"}},"messageId":"id","receiptHandle":"receipt"}]}`
	if string(data) != expected {
		t.Fatalf("SQS event = %s", data)
	}
	records := []doc{{"eventID": "1", "dynamodb": doc{"SequenceNumber": "42"}}}
	data, err = json.Marshal(streamEvent("arn:example", records))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"Records":[{"dynamodb":{"SequenceNumber":"42"},"eventID":"1","eventSource":"aws:dynamodb","eventSourceARN":"arn:example"}]}` || records[0]["eventSourceARN"] != nil {
		t.Fatalf("stream event = %s, original = %v", data, records)
	}
}

func TestLogStreamName(t *testing.T) {
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.FixedZone("UTC+2", 7200))
	id := uuid.MustParse("01234567-89ab-cdef-0123-456789abcdef")
	if got := logStream(now, "$LATEST", id); got != "2026/12/03/[$LATEST]0123456789abcdef0123456789abcdef" {
		t.Fatal(got)
	}
}

func TestRouter(t *testing.T) {
	s, err := Open(t.TempDir(), Options{Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	handler := s.Handler()
	caller := protocol.Caller{Account: "123456789012", Region: "eu-west-1"}
	request := func(method, path, body string, header http.Header) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(protocol.WithCaller(t.Context(), caller), method, path, strings.NewReader(body))
		r.Header = header
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		return recorder
	}
	const base = "/2015-03-31/functions"
	created := request("POST", base, `{"FunctionName":"worker","PackageType":"Image","Code":{"ImageUri":"worker:test"}}`, nil)
	if created.Code != 201 {
		t.Fatalf("create: %d %s", created.Code, created.Body)
	}
	arn := "arn%3Aaws%3Alambda%3Aeu-west-1%3A123456789012%3Afunction%3Aworker"
	out := request("GET", base+"/"+arn+"/configuration?Qualifier=%24LATEST", "", nil)
	if out.Code != 200 || !strings.Contains(out.Body.String(), `"FunctionName":"worker"`) {
		t.Fatalf("configuration: %d %s", out.Code, out.Body)
	}
	dry := request("POST", base+"/worker/invocations", "", http.Header{"X-Amz-Invocation-Type": []string{"DryRun"}})
	if dry.Code != 204 || dry.Body.Len() != 0 {
		t.Fatalf("dry run: %d %s", dry.Code, dry.Body)
	}
	deleted := request("DELETE", base+"/worker", "", nil)
	if deleted.Code != 204 || deleted.Body.Len() != 0 {
		t.Fatalf("delete: %d %s", deleted.Code, deleted.Body)
	}
	absent := request("GET", base+"/worker", "", nil)
	if absent.Code != 404 || absent.Header().Get("X-Amzn-Errortype") != "ResourceNotFoundException" || !strings.Contains(absent.Body.String(), `"Type":"User"`) {
		t.Fatalf("missing: %d %v %s", absent.Code, absent.Header(), absent.Body)
	}
	unknown := request("PATCH", base+"/unknown/path", "", nil)
	if unknown.Code != 404 {
		t.Fatalf("unknown method/path: %d %s", unknown.Code, unknown.Body)
	}
}

func TestRIEFunctionError(t *testing.T) {
	if !rieFunctionError(nil, []byte(`{"errorMessage":"intentional failure","errorType":"ValueError","stackTrace":[]}`)) {
		t.Fatal("missed a headerless RIE exception")
	}
	if rieFunctionError(nil, []byte(`{"errorMessage":"an application response"}`)) {
		t.Fatal("treated an application response as a RIE exception")
	}
}

func TestConsolePersistenceAndRegion(t *testing.T) {
	state := t.TempDir()
	open := func() *Service {
		t.Helper()
		svc, err := Open(state, Options{Runtime: containerstest.New()})
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	s := open()
	caller := protocol.Caller{Account: "123456789012", Region: "eu-west-1"}
	ctx := protocol.WithCaller(t.Context(), caller)
	_, err := s.Table().CallJSON(ctx, "CreateFunction", []byte(`{"FunctionName":"worker","PackageType":"Image","Code":{"ImageUri":"worker:test"},"Publish":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	get := []byte(`{"FunctionName":"worker:1"}`)
	got, err := s.Table().CallJSON(ctx, "GetFunctionConfiguration", get)
	if err != nil || !bytes.Contains(got, []byte(`"Version":"1"`)) {
		t.Fatalf("persisted configuration: %s, %v", got, err)
	}
	caller.Region = "us-east-1"
	if _, err := s.Table().CallJSON(protocol.WithCaller(t.Context(), caller), "GetFunctionConfiguration", get); !isMissing(err) {
		t.Fatalf("function visible in a different region: %v", err)
	}
}

func TestKinesisEvent(t *testing.T) {
	const arn = "arn:aws:kinesis:us-west-2:000000000000:stream/events"
	const role = "arn:aws:iam::000000000000:role/worker"
	got := mustJSON(kinesisEvent(arn, role, "shard-1", []doc{{
		"SequenceNumber": "42", "PartitionKey": "key", "Data": "AP8=", "ApproximateArrivalTimestamp": 123.25,
	}}))
	want := `{"Records":[{"awsRegion":"us-west-2","eventID":"shard-1:42","eventName":"aws:kinesis:record","eventSource":"aws:kinesis","eventSourceARN":"arn:aws:kinesis:us-west-2:000000000000:stream/events","eventVersion":"1.0","invokeIdentityArn":"arn:aws:iam::000000000000:role/worker","kinesis":{"approximateArrivalTimestamp":123.25,"data":"AP8=","kinesisSchemaVersion":"1.0","partitionKey":"key","sequenceNumber":"42"}}]}`
	if string(got) != want {
		t.Fatalf("event = %s, want %s", got, want)
	}
}

package lambda_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
)

// A Node.js function that streams reaches the client while it runs: it writes
// a chunk, then waits for a request the test answers, then writes the rest.
// The test reads the first chunk before it lets the function go on, so it
// passes only if the output is live, through InvokeWithResponseStream and
// through a RESPONSE_STREAM function URL. The same container also covers a
// buffered response, a thrown error, a missing handler and the log tail.
func TestDockerLambdaResponseStreamingIsLive(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	docker := &containers.Docker{}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	if err := docker.Available(ctx); err != nil {
		t.Skipf("Docker unavailable: %v", err)
	}
	st := must[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}, stack.Options{Runtime: docker, Now: awstest.NewClock().Now}))
	defer st.Close()
	// Docker's Linux host gateway needs an address beyond the loopback interface.
	listen := func(h http.Handler) *httptest.Server {
		srv := httptest.NewUnstartedServer(h)
		srv.Listener.Close()
		srv.Listener = must[net.Listener](t)(net.Listen("tcp4", "0.0.0.0:0"))
		srv.Start()
		t.Cleanup(srv.Close)
		return srv
	}
	srv := listen(st.Edge)
	port := func(s *httptest.Server) string { return strings.Split(s.Listener.Addr().String(), ":")[1] }
	endpoint := "http://127.0.0.1:" + port(srv)
	st.SetEndpoint(endpoint)

	// The function waits on this server, which answers when the test says so.
	arrived, release := make(chan struct{}, 1), make(chan struct{})
	gate := listen(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))

	const account = "123456789012"
	c := sdk.NewFromConfig((&awstest.Stack{URL: endpoint}).ConfigAs(account, "test", ""))
	create := func(name, source, handler string, env map[string]string) {
		config := input(name, &types.FunctionCode{ZipFile: archive(t, "main.mjs", source)})
		config.Handler, config.Runtime, config.Timeout = aws.String(handler), types.RuntimeNodejs22x, aws.Int32(30)
		config.Role = aws.String("arn:aws:iam::" + account + ":role/lambda")
		config.Environment = &types.Environment{Variables: env}
		must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, config))
	}
	create("live", `export const handler = awslambda.streamifyResponse(async (event, stream) => {
  const out = awslambda.HttpResponseStream.from(stream, {statusCode: 200, headers: {"x-live": "yes"}});
  out.write("first,");
  await fetch(process.env.GATE_URL);
  out.write("second");
  out.end();
});`, "main.handler", map[string]string{"GATE_URL": "http://host.docker.internal:" + port(gate)})

	// InvokeWithResponseStream: the first chunk arrives while the function waits.
	out := must[*sdk.InvokeWithResponseStreamOutput](t)(c.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{FunctionName: aws.String("live")}))
	stream := out.GetStream()
	var got bytes.Buffer
	var complete *types.InvokeWithResponseStreamCompleteEvent
	released := false
	for event := range stream.Events() {
		switch event := event.(type) {
		case *types.InvokeWithResponseStreamResponseEventMemberPayloadChunk:
			got.Write(event.Value.Payload)
			if !released && strings.HasSuffix(got.String(), "first,") {
				<-arrived
				released = true
				release <- struct{}{}
			}
		case *types.InvokeWithResponseStreamResponseEventMemberInvokeComplete:
			complete = &event.Value
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	stream.Close()
	if !released || !strings.HasSuffix(got.String(), "first,second") || complete == nil || complete.ErrorCode != nil {
		t.Fatalf("InvokeWithResponseStream = %q (released %v), complete = %+v", got.String(), released, complete)
	}

	// The same through a RESPONSE_STREAM function URL.
	must[*sdk.CreateFunctionUrlConfigOutput](t)(c.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: aws.String("live"), AuthType: types.FunctionUrlAuthTypeNone, InvokeMode: types.InvokeModeResponseStream,
	}))
	urls := must[*sdk.ListFunctionUrlConfigsOutput](t)(c.ListFunctionUrlConfigs(ctx, &sdk.ListFunctionUrlConfigsInput{FunctionName: aws.String("live")}))
	domain := must[*url.URL](t)(url.Parse(aws.ToString(urls.FunctionUrlConfigs[0].FunctionUrl)))
	request := must[*http.Request](t)(http.NewRequestWithContext(ctx, "GET", endpoint+"/", nil))
	request.Host = domain.Host
	response := must[*http.Response](t)(http.DefaultClient.Do(request))
	defer response.Body.Close()
	first := make([]byte, len("first,"))
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "first," || response.Header.Get("X-Live") != "yes" {
		t.Fatalf("function URL first chunk = %q, %v, headers %v", first, err, response.Header)
	}
	<-arrived
	release <- struct{}{}
	if rest := must[[]byte](t)(io.ReadAll(response.Body)); string(rest) != "second" {
		t.Fatalf("function URL rest = %q", rest)
	}

	// Output a function returns in one piece (no streamifyResponse), the log tail,
	// a thrown error and a handler that doesn't exist.
	create("buffered", `export const handler = async (event) => { console.log("buffered ran"); return {echo: event}; };`, "main.handler", nil)
	create("thrower", `export const handler = awslambda.streamifyResponse(async (event, stream) => {
  stream.write("partial,");
  throw new Error("thrown after output");
});`, "main.handler", nil)
	create("missing", `export const handler = async () => 1;`, "main.nothere", nil)

	collect := func(name string, tail bool) (string, *types.InvokeWithResponseStreamCompleteEvent) {
		t.Helper()
		in := &sdk.InvokeWithResponseStreamInput{FunctionName: aws.String(name), Payload: []byte(`{"n":1}`)}
		if tail {
			in.LogType = types.LogTypeTail
		}
		out := must[*sdk.InvokeWithResponseStreamOutput](t)(c.InvokeWithResponseStream(ctx, in))
		defer out.GetStream().Close()
		var got bytes.Buffer
		var complete *types.InvokeWithResponseStreamCompleteEvent
		for event := range out.GetStream().Events() {
			switch event := event.(type) {
			case *types.InvokeWithResponseStreamResponseEventMemberPayloadChunk:
				got.Write(event.Value.Payload)
			case *types.InvokeWithResponseStreamResponseEventMemberInvokeComplete:
				complete = &event.Value
			}
		}
		if err := out.GetStream().Err(); err != nil {
			t.Fatal(err)
		}
		return got.String(), complete
	}
	body, done := collect("buffered", true)
	if body != `{"echo":{"n":1}}` || done == nil || done.ErrorCode != nil {
		t.Fatalf("buffered = %q, %+v", body, done)
	}
	tail := string(must[[]byte](t)(base64.StdEncoding.DecodeString(aws.ToString(done.LogResult))))
	start, ran, end, report := strings.Index(tail, "START RequestId:"), strings.Index(tail, "buffered ran"), strings.Index(tail, "END RequestId:"), strings.Index(tail, "REPORT RequestId:")
	if start < 0 || !(start < ran && ran < end && end < report) {
		t.Fatalf("log tail is out of order or incomplete: %q", tail)
	}
	body, done = collect("thrower", false)
	if !strings.HasSuffix(body, "partial,") || done == nil || aws.ToString(done.ErrorCode) != "Unhandled" || !strings.Contains(aws.ToString(done.ErrorDetails), "thrown after output") {
		t.Fatalf("thrower = %q, %+v", body, done)
	}
	body, done = collect("missing", false)
	if done == nil || aws.ToString(done.ErrorCode) != "Runtime.HandlerNotFound" {
		t.Fatalf("missing handler = %q, %+v", body, done)
	}
}

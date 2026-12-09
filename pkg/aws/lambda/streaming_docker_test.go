package lambda_test

import (
	"bytes"
	"context"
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

// This test checks the framing, the status, headers and body a client sees.
// TestDockerLambdaResponseStreamingIsLive checks when the first byte arrives.
func TestDockerLambdaResponseStreaming(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	docker := &containers.Docker{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	if err := docker.Available(ctx); err != nil {
		t.Skipf("Docker unavailable: %v", err)
	}
	st := must[*stack.Stack](t)(stack.Open(&awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}, stack.Options{Runtime: docker, Now: awstest.NewClock().Now}))
	defer st.Close()
	srv := httptest.NewUnstartedServer(st.Edge)
	srv.Listener.Close()
	// Docker's Linux host gateway needs an address beyond the loopback interface.
	srv.Listener = must[net.Listener](t)(net.Listen("tcp4", "0.0.0.0:0"))
	srv.Start()
	defer srv.Close()
	endpoint := "http://127.0.0.1:" + strings.Split(srv.Listener.Addr().String(), ":")[1]
	st.SetEndpoint(endpoint)
	const account = "123456789012"
	c := sdk.NewFromConfig((&awstest.Stack{URL: endpoint}).ConfigAs(account, "test", ""))

	config := input("streamer", &types.FunctionCode{ZipFile: archive(t, "main.mjs", `export const handler = awslambda.streamifyResponse(async (event, stream) => {
  const out = awslambda.HttpResponseStream.from(stream, {statusCode: 201, headers: {"x-stream": "node"}});
  for (const part of ["one,", "two,", "three"]) {
    out.write(part);
  }
  out.end();
});`)})
	config.Handler, config.Runtime, config.Timeout = aws.String("main.handler"), types.RuntimeNodejs22x, aws.Int32(30)
	config.Role = aws.String("arn:aws:iam::" + account + ":role/lambda")
	must[*sdk.CreateFunctionOutput](t)(c.CreateFunction(ctx, config))

	out := must[*sdk.InvokeWithResponseStreamOutput](t)(c.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{FunctionName: aws.String("streamer")}))
	stream := out.GetStream()
	defer stream.Close()
	var got bytes.Buffer
	complete := false
	for event := range stream.Events() {
		switch event := event.(type) {
		case *types.InvokeWithResponseStreamResponseEventMemberPayloadChunk:
			got.Write(event.Value.Payload)
		case *types.InvokeWithResponseStreamResponseEventMemberInvokeComplete:
			complete = event.Value.ErrorCode == nil
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	wantPrelude := `{"statusCode":201,"headers":{"x-stream":"node"}}` + strings.Repeat("\x00", 8)
	if got.String() != wantPrelude+"one,two,three" || !complete {
		t.Fatalf("InvokeWithResponseStream = %q, complete = %v", got.String(), complete)
	}

	must[*sdk.CreateFunctionUrlConfigOutput](t)(c.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: aws.String("streamer"), AuthType: types.FunctionUrlAuthTypeNone, InvokeMode: types.InvokeModeResponseStream,
	}))
	urls := must[*sdk.ListFunctionUrlConfigsOutput](t)(c.ListFunctionUrlConfigs(ctx, &sdk.ListFunctionUrlConfigsInput{FunctionName: aws.String("streamer")}))
	domain := must[*url.URL](t)(url.Parse(aws.ToString(urls.FunctionUrlConfigs[0].FunctionUrl)))
	request := must[*http.Request](t)(http.NewRequestWithContext(ctx, "GET", endpoint+"/", nil))
	request.Host = domain.Host
	response := must[*http.Response](t)(http.DefaultClient.Do(request))
	defer response.Body.Close()
	body := must[[]byte](t)(io.ReadAll(response.Body))
	if response.StatusCode != 201 || response.Header.Get("X-Stream") != "node" || string(body) != "one,two,three" {
		t.Fatalf("function URL = %d %v %q", response.StatusCode, response.Header, body)
	}
}

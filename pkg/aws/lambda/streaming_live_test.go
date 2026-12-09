package lambda_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/lambda/lambdatest"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// A streaming function's first chunk reaches the client while the function is
// still running. The function holds its second write until the test has read
// the first chunk, so the test passes only if the output is live.
func TestClientInvokeWithResponseStreamIsLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // a backstop for a stream that never goes live
	defer cancel()
	release := make(chan struct{})
	fake := containerstest.New()
	fake.Handler = lambdatest.Handler(func(inv *lambdatest.Invocation, resp *lambdatest.Response) {
		resp.Write([]byte("first"))
		<-release
		if bytes.Contains(inv.Payload, []byte("fail")) {
			resp.Fail("Error", "broke after first")
			return
		}
		resp.Write([]byte("second"))
	})
	_, _, client := setup(t, lambda.Options{Runtime: fake})
	must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, input("live", &types.FunctionCode{ZipFile: archive(t, "main.py", "")})))

	for _, tc := range []struct{ payload, want, code, details string }{
		{`{}`, "firstsecond", "", ""},
		{`"fail"`, "first", "Unhandled", "broke after first"},
	} {
		out := must[*sdk.InvokeWithResponseStreamOutput](t)(client.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{
			FunctionName: aws.String("live"), Payload: []byte(tc.payload),
		}))
		stream := out.GetStream()
		var got bytes.Buffer
		var complete *types.InvokeWithResponseStreamCompleteEvent
		released := false
		for event := range stream.Events() {
			switch event := event.(type) {
			case *types.InvokeWithResponseStreamResponseEventMemberPayloadChunk:
				got.Write(event.Value.Payload)
				if !released {
					if got.String() != "first" {
						t.Fatalf("first chunk = %q", got.String())
					}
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
		if got.String() != tc.want || complete == nil || aws.ToString(complete.ErrorCode) != tc.code || aws.ToString(complete.ErrorDetails) != tc.details {
			t.Fatalf("%s: stream = %q, complete = %+v", tc.payload, got.String(), complete)
		}
	}
}

func TestFunctionURLResponseStreamIsLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // a backstop for a stream that never goes live
	defer cancel()
	release := make(chan struct{})
	fake := containerstest.New()
	fake.Handler = lambdatest.Handler(func(inv *lambdatest.Invocation, resp *lambdatest.Response) {
		resp.Write([]byte(streamPrelude + "first,"))
		<-release
		resp.Write([]byte("second"))
	})
	edge, _, client := setup(t, lambda.Options{Runtime: fake, Random: bytes.NewReader(make([]byte, 64))})
	must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, input("live-url", &types.FunctionCode{ZipFile: archive(t, "main.py", "")})))
	cfg := must[*sdk.CreateFunctionUrlConfigOutput](t)(client.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: aws.String("live-url"), AuthType: types.FunctionUrlAuthTypeNone, InvokeMode: types.InvokeModeResponseStream,
	}))
	domain := must[*url.URL](t)(url.Parse(aws.ToString(cfg.FunctionUrl)))
	request := must[*http.Request](t)(http.NewRequestWithContext(ctx, "GET", edge.URL+"/", nil))
	request.Host = domain.Host
	// The response headers and the first chunk arrive while the function waits.
	response := must[*http.Response](t)(http.DefaultClient.Do(request))
	defer response.Body.Close()
	first := make([]byte, len("first,"))
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "first," {
		t.Fatalf("first chunk = %q, %v", first, err)
	}
	if response.StatusCode != 202 || response.Header.Get("X-Stream") != "yes" || response.Header.Get("Set-Cookie") != "a=1" {
		t.Fatalf("response = %d %v", response.StatusCode, response.Header)
	}
	release <- struct{}{}
	rest := must[[]byte](t)(io.ReadAll(response.Body))
	if string(rest) != "second" {
		t.Fatalf("rest = %q", rest)
	}
}

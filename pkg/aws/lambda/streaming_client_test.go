package lambda_test

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"gcp-local/pkg/aws/lambda"
	"gcp-local/pkg/containers"
	"gcp-local/pkg/containers/containerstest"
)

const streamPrelude = `{"statusCode":202,"headers":{"x-stream":"yes"},"cookies":["a=1"]}` + "\x00\x00\x00\x00\x00\x00\x00\x00"

// streamingFunction answers like a Node.js function that writes through
// awslambda.HttpResponseStream.from, and fails when the event asks it to.
func streamingFunction(t *testing.T, body string) *containerstest.Runtime {
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			if bytes.Contains(data, []byte("fail")) {
				w.Header().Set("Lambda-Runtime-Function-Error-Type", "Unhandled")
				io.WriteString(w, `{"errorType":"Error","errorMessage":"stream broke"}`)
				return
			}
			io.WriteString(w, streamPrelude+body)
		})
	}
	return fake
}

func TestClientInvokeWithResponseStream(t *testing.T) {
	ctx := t.Context()
	// Larger than one chunk, so the output arrives in several events.
	body := strings.Repeat("0123456789", 5000)
	_, _, client := setup(t, lambda.Options{Runtime: streamingFunction(t, body)})
	must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, input("streamer", &types.FunctionCode{ZipFile: archive(t, "main.py", "")})))

	out := must[*sdk.InvokeWithResponseStreamOutput](t)(client.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{FunctionName: aws.String("streamer")}))
	stream := out.GetStream()
	defer stream.Close()
	var got bytes.Buffer
	chunks := 0
	var complete *types.InvokeWithResponseStreamCompleteEvent
	for event := range stream.Events() {
		switch event := event.(type) {
		case *types.InvokeWithResponseStreamResponseEventMemberPayloadChunk:
			got.Write(event.Value.Payload)
			chunks++
		case *types.InvokeWithResponseStreamResponseEventMemberInvokeComplete:
			complete = &event.Value
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if got.String() != streamPrelude+body || chunks < 2 || out.StatusCode != 200 || aws.ToString(out.ExecutedVersion) != "$LATEST" {
		t.Fatalf("stream = %d bytes in %d chunks, status %d, version %s", got.Len(), chunks, out.StatusCode, aws.ToString(out.ExecutedVersion))
	}
	if complete == nil || complete.ErrorCode != nil {
		t.Fatalf("InvokeComplete = %+v", complete)
	}

	failed := must[*sdk.InvokeWithResponseStreamOutput](t)(client.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{
		FunctionName: aws.String("streamer"), Payload: []byte(`"fail"`),
	}))
	defer failed.GetStream().Close()
	complete = nil
	for event := range failed.GetStream().Events() {
		if e, ok := event.(*types.InvokeWithResponseStreamResponseEventMemberInvokeComplete); ok {
			complete = &e.Value
		}
	}
	if complete == nil || aws.ToString(complete.ErrorCode) != "Unhandled" || aws.ToString(complete.ErrorDetails) != "stream broke" {
		t.Fatalf("failed InvokeComplete = %+v", complete)
	}

	_, err := client.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{
		FunctionName: aws.String("streamer"), InvocationType: types.ResponseStreamingInvocationType("Event"),
	})
	checkError(t, err, "InvalidParameterValueException")
	_, err = client.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{FunctionName: aws.String("absent")})
	checkError(t, err, "ResourceNotFoundException")

	dry := must[*sdk.InvokeWithResponseStreamOutput](t)(client.InvokeWithResponseStream(ctx, &sdk.InvokeWithResponseStreamInput{
		FunctionName: aws.String("streamer"), InvocationType: types.ResponseStreamingInvocationTypeDryRun,
	}))
	defer dry.GetStream().Close()
	if dry.StatusCode != 204 {
		t.Fatalf("dry run status = %d", dry.StatusCode)
	}
}

func TestFunctionURLResponseStream(t *testing.T) {
	ctx := t.Context()
	edge, _, client := setup(t, lambda.Options{Runtime: streamingFunction(t, "chunked body"), Random: bytes.NewReader(make([]byte, 64))})
	must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, input("streamer", &types.FunctionCode{ZipFile: archive(t, "main.py", "")})))
	cfg := must[*sdk.CreateFunctionUrlConfigOutput](t)(client.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: aws.String("streamer"), AuthType: types.FunctionUrlAuthTypeNone, InvokeMode: types.InvokeModeResponseStream,
	}))
	domain := must[*url.URL](t)(url.Parse(aws.ToString(cfg.FunctionUrl)))
	request := must[*http.Request](t)(http.NewRequestWithContext(ctx, "GET", edge.URL+"/", nil))
	request.Host = domain.Host
	response := must[*http.Response](t)(http.DefaultClient.Do(request))
	defer response.Body.Close()
	data := must[[]byte](t)(io.ReadAll(response.Body))
	if response.StatusCode != 202 || response.Header.Get("X-Stream") != "yes" || response.Header.Get("Set-Cookie") != "a=1" || string(data) != "chunked body" {
		t.Fatalf("response = %d %v %q", response.StatusCode, response.Header, data)
	}
}

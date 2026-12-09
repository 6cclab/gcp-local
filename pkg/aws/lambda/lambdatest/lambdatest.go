// Package lambdatest runs fake Lambda functions against the Runtime API
// aws-local hosts for a streaming invocation, as a runtime in a container
// would: it asks for work, then answers in one piece or as a stream.
package lambdatest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/containers"
)

// Invocation is what the runtime received from the API.
type Invocation struct {
	ID      string
	Payload []byte
	// Header is the invocation's Lambda-Runtime-* headers.
	Header http.Header
	// Env is the container's environment.
	Env map[string]string
}

// Function is a fake function: it answers through resp. A function that
// returns without answering sends an empty response.
type Function func(inv *Invocation, resp *Response)

// Handler returns a containerstest.Runtime Handler that runs fn as the
// function in each container the service starts behind a Runtime API. The
// container's own HTTP face answers 404, as a runtime that isn't the RIE does.
func Handler(fn Function) func(containers.Container) http.Handler {
	return func(c containers.Container) http.Handler {
		if api := c.Env["AWS_LAMBDA_RUNTIME_API"]; api != "" {
			go Run(context.Background(), "http://"+api, c.Env, fn)
		}
		return http.NotFoundHandler()
	}
}

// Run is the runtime loop: it takes invocations from the Runtime API at base
// until the API goes away.
func Run(ctx context.Context, base string, env map[string]string, fn Function) {
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/2018-06-01/runtime/invocation/next", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		payload, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return
		}
		inv := &Invocation{ID: res.Header.Get("Lambda-Runtime-Aws-Request-Id"), Payload: payload, Header: res.Header, Env: env}
		resp := &Response{ctx: ctx, base: base + "/2018-06-01/runtime/invocation/" + inv.ID}
		fn(inv, resp)
		resp.Close()
	}
}

// Response is how a fake function answers one invocation.
type Response struct {
	ctx   context.Context
	base  string
	pipe  *io.PipeWriter
	trail http.Header
	done  chan struct{}
	ended bool
}

// Write sends output as a streamed response (Lambda-Runtime-Function-Response-Mode:
// streaming, chunked), starting the stream on the first call.
func (r *Response) Write(p []byte) {
	if r.ended {
		return
	}
	if r.pipe == nil {
		pr, pw := io.Pipe()
		r.pipe, r.done = pw, make(chan struct{})
		r.trail = http.Header{errorTypeHeader: nil, errorBodyHeader: nil}
		req, _ := http.NewRequestWithContext(r.ctx, http.MethodPost, r.base+"/response", pr)
		req.Header.Set("Lambda-Runtime-Function-Response-Mode", "streaming")
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = -1
		req.Trailer = r.trail
		go func() {
			defer close(r.done)
			if res, err := http.DefaultClient.Do(req); err == nil {
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		}()
	}
	r.pipe.Write(p)
}

// Reply sends output as a buffered response, in one request.
func (r *Response) Reply(body []byte) {
	if r.ended {
		return
	}
	r.ended = true
	r.post("/response", nil, body)
}

// Fail reports that the function failed. After Write it ends the stream with
// the error in trailers, as a runtime does; before, it posts the error.
func (r *Response) Fail(errorType, message string) {
	if r.ended {
		return
	}
	body, _ := json.Marshal(map[string]any{"errorMessage": message, "errorType": errorType})
	if r.pipe != nil {
		r.trail.Set(errorTypeHeader, errorType)
		r.trail.Set(errorBodyHeader, base64.StdEncoding.EncodeToString(body))
		r.Close()
		return
	}
	r.ended = true
	r.post("/error", http.Header{errorTypeHeader: {errorType}}, body)
}

// Close ends the response: a stream ends, and an unanswered invocation gets
// an empty response.
func (r *Response) Close() {
	if r.ended {
		return
	}
	r.ended = true
	if r.pipe != nil {
		r.pipe.Close()
		<-r.done
		return
	}
	r.post("/response", nil, nil)
}

func (r *Response) post(path string, header http.Header, body []byte) {
	req, _ := http.NewRequestWithContext(r.ctx, http.MethodPost, r.base+path, bytes.NewReader(body))
	for k, v := range header {
		req.Header[k] = v
	}
	if res, err := http.DefaultClient.Do(req); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
}

// InitFail reports that the runtime couldn't start.
func InitFail(base, errorType, message string) {
	body, _ := json.Marshal(map[string]any{"errorMessage": message, "errorType": errorType})
	req, _ := http.NewRequest(http.MethodPost, strings.TrimSuffix(base, "/")+"/2018-06-01/runtime/init/error", bytes.NewReader(body))
	req.Header.Set(errorTypeHeader, errorType)
	if res, err := http.DefaultClient.Do(req); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
}

const (
	errorTypeHeader = "Lambda-Runtime-Function-Error-Type"
	errorBodyHeader = "Lambda-Runtime-Function-Error-Body"
)

package lambda

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
)

// liveGrace is how much longer than the function's timeout the pool waits on
// the Runtime API, which enforces the timeout itself.
const liveGrace = 30 * time.Second

// executeLive runs an invocation in a container behind the Runtime API
// (runtimeapi.go) and streams its output to live. The caller holds r.mu.
func (s *Service) executeLive(ctx context.Context, ref functionRef, cfg doc, payload []byte, tail bool, live *liveOutput,
	r *runner, key, endpoint string, credentials executionCredentials, revision string) (doc, error) {
	header := http.Header{"Content-Type": []string{"application/json"}}
	if live.clientContext != "" {
		header.Set("X-Amz-Client-Context", live.clientContext)
	}
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, invocationPath, nil)
	s.pool.Forward(live, request, key, containers.Request{
		Label: "Function " + ref.name, Version: revision, Path: invocationPath, Header: header, Body: payload,
		Timeout: time.Duration(cfg.integer("Timeout"))*time.Second + liveGrace,
		Start: func(ctx context.Context) (string, func(context.Context), error) {
			return s.startRuntimeContainer(ctx, ref, cfg, key, endpoint, credentials, r)
		},
	})
	logs := r.logs
	if message := live.failure(); message != "" || live.status == 0 {
		s.pool.Stop(context.WithoutCancel(ctx), key)
		r.logs = nil
		if message == "" {
			message = "The function container sent no response."
		}
		return nil, protocol.Errorf(502, "ServiceException", "%s", strings.TrimSpace(message))
	}
	out := doc{"StatusCode": 200, "ExecutedVersion": cfg.str("Version")}
	if errorType, message := live.functionError(); errorType != "" {
		out["FunctionError"] = "Unhandled"
		out["ErrorCode"] = errorCode(errorType)
		if message != "" {
			out["ErrorDetails"] = message
		}
	}
	s.awaitLogs(ctx, logs, tail, out)
	if live.header.Get(restartHeader) != "" {
		// A function that timed out or exited can't take another invocation.
		s.pool.Stop(context.WithoutCancel(ctx), key)
		r.logs = nil
	}
	return out, nil
}

// startRuntimeContainer starts a function's container with its Runtime API,
// and returns the address the pool sends invocations to.
func (s *Service) startRuntimeContainer(ctx context.Context, ref functionRef, cfg doc, key, endpoint string,
	credentials executionCredentials, r *runner) (string, func(context.Context), error) {
	logs := newCapture()
	c, err := s.container(ctx, ref, cfg, key, endpoint, credentials, logs)
	if err != nil {
		return "", nil, err
	}
	ln, host, err := runtimeListener(ctx, s.opts.Runtime)
	if err != nil {
		return "", nil, fmt.Errorf("could not listen for the function's Runtime API: %w", err)
	}
	version, memory := cfg.str("Version"), cfg.integer("MemorySize")
	_, docker := s.opts.Runtime.(*containers.Docker)
	api := newRuntimeAPI(ref.arn(), time.Duration(cfg.integer("Timeout"))*time.Second, s.opts.Now, runtimeHooks{
		Start: func(id string) {
			logs.emit(fmt.Sprintf("START RequestId: %s Version: %s", id, version))
		},
		Done: func(id string, took time.Duration, errorType string) {
			if docker {
				// Docker streams the function's output on its own connection.
				// Let what the function printed arrive before END and REPORT.
				logs.settle(50*time.Millisecond, 500*time.Millisecond)
			}
			logs.emit("END RequestId: " + id)
			report := fmt.Sprintf("REPORT RequestId: %s\tDuration: %.2f ms\tBilled Duration: %d ms\tMemory Size: %d MB\tMax Memory Used: %d MB",
				id, float64(took.Microseconds())/1000, max(1, int(took.Round(time.Millisecond)/time.Millisecond)), memory, memory)
			if errorType == "Sandbox.Timedout" {
				report += "\tStatus: timeout"
			}
			logs.emit(report)
		},
	})
	srv := &http.Server{Handler: api.Handler()}
	go srv.Serve(ln)
	shutdown := func() {
		api.Close()
		srv.Close()
	}
	c.Env["AWS_LAMBDA_RUNTIME_API"] = host
	c.Env["AWS_LAMBDA_INITIALIZATION_TYPE"] = "on-demand"
	c.Unpublished = true
	c.Name += "-" + rand.Text()
	c.Stdout, c.Stderr = onClose(c.Stdout, api.Exited), onClose(c.Stderr, api.Exited)
	if _, err := s.opts.Runtime.Start(ctx, c); err != nil {
		shutdown()
		return "", nil, err
	}
	r.logs = logs
	return ln.Addr().String(), func(ctx context.Context) {
		s.opts.Runtime.Stop(ctx, c.Name)
		shutdown()
	}, nil
}

// onClose calls exited once, when the container's output ends, which is
// when the container has.
func onClose(w io.Writer, exited func()) io.Writer {
	var once sync.Once
	return &closeNotifier{Writer: w, once: &once, exited: exited}
}

type closeNotifier struct {
	io.Writer
	once   *sync.Once
	exited func()
}

func (c *closeNotifier) Close() error {
	var err error
	if closer, ok := c.Writer.(io.Closer); ok {
		err = closer.Close()
	}
	c.once.Do(c.exited)
	return err
}

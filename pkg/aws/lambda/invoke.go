package lambda

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/logs"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/google/uuid"
)

const invocationPath = "/2015-03-31/functions/function/invocations"

func payloadOf(value any) json.RawMessage {
	if raw, ok := value.(json.RawMessage); ok && len(raw) > 0 {
		return raw
	}
	if value != nil {
		if data, err := json.Marshal(value); err == nil && string(data) != "null" {
			return data
		}
	}
	return json.RawMessage(`{}`)
}

func (s *Service) invoke(ctx context.Context, c protocol.Caller, in doc) (doc, error) {
	ref, err := resolve(c, in.str("FunctionName"), in.str("Qualifier"))
	if err != nil {
		return nil, err
	}
	db, err := s.store(c)
	if err != nil {
		return nil, err
	}
	cfg, err := ref.configuration(db)
	if err != nil {
		return nil, err
	}
	payload := payloadOf(in["Payload"])
	if !json.Valid(payload) {
		return nil, protocol.Errorf(400, "InvalidRequestContentException", "Could not parse request body into json.")
	}
	switch in.str("InvocationType") {
	case "DryRun":
		return doc{"StatusCode": 204}, nil
	case "Event":
		if err := s.async(ctx, ref, cfg, payload); err != nil {
			return nil, err
		}
		return doc{"StatusCode": 202}, nil
	case "", "RequestResponse":
		if sink := liveSinkFrom(ctx); sink != nil {
			live := newLiveOutput(sink, false)
			live.clientContext = in.str("ClientContext")
			return s.execute(ctx, ref, cfg, payload, in.str("LogType") == "Tail", live)
		}
		return s.run(ctx, ref, cfg, payload, in.str("LogType") == "Tail")
	default:
		return nil, invalid("Invalid InvocationType: %s", in.str("InvocationType"))
	}
}

// InvokeTarget calls a function synchronously for another local service.
func (s *Service) InvokeTarget(ctx context.Context, arn string, payload []byte) ([]byte, error) {
	if !s.begin() {
		return nil, fmt.Errorf("Lambda is closing")
	}
	defer s.active.Done()
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return nil, err
	}
	out, err := s.invoke(ctx, protocol.Caller{Account: a.Account, Region: a.Region}, doc{
		"FunctionName": arn, "Payload": json.RawMessage(payload),
	})
	if err != nil {
		return nil, err
	}
	if failure := out.str("FunctionError"); failure != "" {
		return nil, fmt.Errorf("Lambda %s returned %s", arn, failure)
	}
	return payloadOf(out["Payload"]), nil
}

func (s *Service) Receive(ctx context.Context, arn string, msg awslocal.Message) error {
	if !s.begin() {
		return fmt.Errorf("Lambda is closing")
	}
	defer s.active.Done()
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return err
	}
	c := protocol.Caller{Account: a.Account, Region: a.Region}
	ref, err := resolve(c, arn, "")
	if err != nil {
		return err
	}
	db, err := s.store(c)
	if err != nil {
		return err
	}
	cfg, err := ref.configuration(db)
	if err != nil {
		return err
	}
	return s.async(ctx, ref, cfg, bytes.Clone(msg.Body))
}

func (s *Service) async(ctx context.Context, ref functionRef, cfg doc, payload []byte) error {
	if !s.begin() {
		return fmt.Errorf("Lambda is closing")
	}
	id := revision()
	go func() {
		defer s.active.Done()
		out, err := s.run(context.WithoutCancel(ctx), ref, cfg, payload, false)
		if err != nil || out.str("FunctionError") != "" {
			log.Printf("lambda: %s request %s failed: %v %s", ref.arn(), id, err, out["Payload"])
		}
		if s.destinationTargets != nil {
			s.deliverInvocation(context.WithoutCancel(ctx), ref, id, payload, out, err)
		}
	}()
	return nil
}

type runner struct {
	mu       sync.Mutex
	version  string
	instance string
	logs     *capture
}

// Retiring a container must not hold up a callback from that same container.
func (s *Service) retire(ctx context.Context, ref functionRef, cfg doc) {
	prefix := ref.key(ref.qualifier)
	if !s.begin() {
		return
	}
	go func() {
		defer s.active.Done()
		s.runners.Range(func(key, value any) bool {
			name := strings.TrimSuffix(key.(string), streamKeySuffix)
			match := name == prefix || ref.qualifier == "" && strings.HasPrefix(name, prefix)
			if !match {
				return true
			}
			r := value.(*runner)
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.instance == cfg.str("_instance") {
				stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				s.pool.Stop(stop, key.(string))
				r.logs, r.version = nil, ""
			}
			return true
		})
	}()
}

// streamKeySuffix names the container a function keeps for streaming
// invocations, apart from the one the Runtime Interface Emulator serves.
const streamKeySuffix = "#stream"

// run invokes a function and returns its whole output.
func (s *Service) run(ctx context.Context, ref functionRef, cfg doc, payload []byte, tail bool) (doc, error) {
	return s.execute(ctx, ref, cfg, payload, tail, nil)
}

// execute invokes a function. With live set, the function runs behind the
// Runtime API aws-local hosts (runtimeapi.go) and its output goes to live as
// the function writes it; the result carries no Payload.
func (s *Service) execute(ctx context.Context, ref functionRef, cfg doc, payload []byte, tail bool, live *liveOutput) (out doc, runErr error) {
	start := s.opts.Now()
	concurrent, finish, err := s.admit(ref)
	if err != nil {
		var api *protocol.Error
		if errors.As(err, &api) && api.Code == "TooManyRequestsException" {
			s.invocationMetrics(ctx, ref, start, 0, false, true)
		}
		return nil, err
	}
	defer func() {
		finish()
		s.invocationMetrics(ctx, ref, start, concurrent, runErr != nil || out.str("FunctionError") != "", false)
	}()
	version := cfg.str("Version")
	key := ref.key(version)
	if live != nil {
		key += streamKeySuffix
		live.version = version
	}
	entry, _ := s.runners.LoadOrStore(key, &runner{})
	r := entry.(*runner)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	endpoint := ""
	if s.opts.Endpoint != nil {
		endpoint = callbackEndpoint(s.opts.Endpoint())
	}
	r.instance = cfg.str("_instance")
	identity := doc{"endpoint": endpoint}
	for _, field := range []string{"_instance", "Layers", "CodeSha256", "Handler", "Runtime", "Environment", "ImageConfig", "MemorySize", "Timeout"} {
		identity[field] = cfg[field]
	}
	var credentials executionCredentials
	if s.opts.ExecutionCredentials != nil {
		var err error
		credentials.key, credentials.secret, credentials.token, _, err = s.opts.ExecutionCredentials(ctx, cfg.str("Role"), ref.arn(), ref.account)
		if err != nil {
			return nil, err
		}
		identity["Role"] = cfg["Role"]
		identity["AccessKeyID"] = credentials.key
	}
	data, _ := json.Marshal(identity)
	revision := fmt.Sprintf("%x", sha256.Sum256(data))
	if r.version != revision {
		s.pool.Stop(ctx, key)
		r.logs = nil
		r.version = revision
	}
	if r.logs != nil {
		r.logs.reset()
	}
	if live != nil {
		return s.executeLive(ctx, ref, cfg, payload, tail, live, r, key, endpoint, credentials, revision)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, invocationPath, nil)
	s.pool.Forward(recorder, request, key, containers.Request{
		Label: "Function " + ref.name, Version: revision, Path: invocationPath,
		Header: http.Header{"Content-Type": []string{"application/json"}}, Body: payload, Timeout: time.Duration(cfg.integer("Timeout")) * time.Second,
		Container: func(ctx context.Context) (containers.Container, error) {
			capture := newCapture()
			c, err := s.container(ctx, ref, cfg, key, endpoint, credentials, capture)
			if err == nil {
				r.logs = capture
			}
			return c, err
		},
	})
	body := json.RawMessage(recorder.Body.Bytes())
	functionError := rieFunctionError(recorder.Header(), body)
	if recorder.Code >= 400 && !functionError {
		s.pool.Stop(context.WithoutCancel(ctx), key)
		r.logs = nil
		return nil, protocol.Errorf(502, "ServiceException", "%s", strings.TrimSpace(string(body)))
	}
	out = doc{"StatusCode": 200, "ExecutedVersion": version, "Payload": body}
	if functionError {
		out["FunctionError"] = "Unhandled"
	}
	s.awaitLogs(ctx, r.logs, tail, out)
	return out, nil
}

// awaitLogs adds the log tail to out when asked for. Docker streams logs on a
// separate connection from the response, so it first waits for the REPORT line.
func (s *Service) awaitLogs(ctx context.Context, logs *capture, tail bool, out doc) {
	if logs == nil {
		return
	}
	if _, docker := s.opts.Runtime.(*containers.Docker); docker {
		wait, cancel := context.WithTimeout(ctx, time.Second)
		select {
		case <-logs.report:
		case <-wait.Done():
		}
		cancel()
	}
	if tail {
		out["LogResult"] = base64.StdEncoding.EncodeToString(logs.tail())
	}
}

func rieFunctionError(header http.Header, body []byte) bool {
	if header.Get("Lambda-Runtime-Function-Error-Type") != "" || header.Get("X-Amz-Function-Error") != "" {
		return true
	}
	// RIE can return an exception document with HTTP 200 and no error header.
	var failure struct {
		ErrorMessage *string `json:"errorMessage"`
		ErrorType    string  `json:"errorType"`
	}
	return json.Unmarshal(body, &failure) == nil && failure.ErrorMessage != nil && failure.ErrorType != ""
}

func callbackEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		if p := u.Port(); p != "" {
			u.Host = net.JoinHostPort("host.docker.internal", p)
		} else {
			u.Host = "host.docker.internal"
		}
	}
	return u.String()
}

func logStream(now time.Time, version string, id uuid.UUID) string {
	return fmt.Sprintf("%s/[%s]%x", now.UTC().Format("2006/01/02"), version, id[:])
}

type executionCredentials struct{ key, secret, token string }

func (s *Service) container(ctx context.Context, ref functionRef, cfg doc, key, endpoint string, credentials executionCredentials, buffer *capture) (containers.Container, error) {
	version := cfg.str("Version")
	group, stream := "/aws/lambda/"+ref.name, logStream(s.opts.Now(), version, uuid.New())
	env := map[string]string{}
	for k, v := range cfg.obj("Environment").obj("Variables") {
		if str, ok := v.(string); ok {
			env[k] = str
		}
	}
	delete(env, "AWS_SESSION_TOKEN")
	for k, v := range map[string]string{
		"AWS_LAMBDA_FUNCTION_NAME": ref.name, "AWS_LAMBDA_FUNCTION_VERSION": version,
		"AWS_LAMBDA_FUNCTION_MEMORY_SIZE": strconv.Itoa(cfg.integer("MemorySize")),
		"AWS_LAMBDA_FUNCTION_TIMEOUT":     strconv.Itoa(cfg.integer("Timeout")),
		"AWS_LAMBDA_LOG_GROUP_NAME":       group, "AWS_LAMBDA_LOG_STREAM_NAME": stream,
		"AWS_REGION": ref.region, "AWS_DEFAULT_REGION": ref.region, "AWS_ENDPOINT_URL": endpoint,
		"AWS_ACCESS_KEY_ID": ref.account, "AWS_SECRET_ACCESS_KEY": "test",
	} {
		env[k] = v
	}
	if credentials.key != "" {
		env["AWS_ACCESS_KEY_ID"] = credentials.key
		env["AWS_SECRET_ACCESS_KEY"] = credentials.secret
		env["AWS_SESSION_TOKEN"] = credentials.token
	}
	emit := func(line string) {
		if s.opts.Logs != nil {
			err := s.opts.Logs.Write(context.Background(), ref.account, ref.region, group, stream, []logs.Event{{Timestamp: s.opts.Now(), Message: line}})
			if err != nil {
				log.Printf("lambda: write logs for %s: %v", ref.arn(), err)
			}
		}
		buffer.append(line)
	}
	buffer.emit = emit
	hash := sha256.Sum256([]byte(key))
	c := containers.Container{Name: fmt.Sprintf("aws-local-lambda-%s-%x", s.stateKey, hash[:8]), Port: "8080",
		Platform: "linux/" + runtime.GOARCH, Labels: s.labels(), Env: env, Stdout: &lineWriter{emit: emit}, Stderr: &lineWriter{emit: emit}}
	if cfg.str("PackageType") == "Image" {
		c.Image = cfg.str("_image")
		if err := s.pullFunctionImage(ctx, c.Image); err != nil {
			return c, err
		}
		err := s.configureImage(ctx, &c, cfg.obj("ImageConfig"))
		return c, err
	} else {
		image, err := runtimeImage(cfg.str("Runtime"))
		if err != nil {
			return c, err
		}
		c.Image, c.Args = image, []string{cfg.str("Handler")}
		c.Mounts = map[string]string{cfg.str("_zip"): "/var/task:ro"}
		dir, err := s.layerMount(ref, cfg)
		if err != nil {
			return c, err
		}
		if dir != "" {
			c.Mounts[dir] = "/opt:ro"
			if version, ok := strings.CutPrefix(cfg.str("Runtime"), "python"); ok && env["PYTHONPATH"] == "" {
				env["PYTHONPATH"] = "/var/task:/opt/python/lib/python" + version + "/site-packages:/opt/python:/var/runtime"
			}
		}
	}
	return c, s.opts.Runtime.Pull(ctx, c.Image, nil)
}

func (s *Service) pullFunctionImage(ctx context.Context, image string) error {
	if privateECR.MatchString(image) {
		return s.checkImageSource(ctx, image)
	}
	host, _, _ := strings.Cut(image, "/")
	name, _, err := net.SplitHostPort(host)
	if docker, ok := s.opts.Runtime.(*containers.Docker); ok && err == nil &&
		(name == "localhost" || name == "127.0.0.1" || name == "::1") {
		return docker.PullRegistry(ctx, image, nil)
	}
	return s.opts.Runtime.Pull(ctx, image, nil)
}

func (s *Service) configureImage(ctx context.Context, c *containers.Container, image doc) error {
	c.Command, c.Args = stringsOf(image["EntryPoint"]), stringsOf(image["Command"])
	dir := image.str("WorkingDirectory")
	if docker, ok := s.opts.Runtime.(*containers.Docker); ok && (dir != "" || len(c.Command) > 0 && len(c.Args) == 0) {
		// Overriding Docker's entrypoint clears its CMD. Restore whichever image
		// defaults Lambda did not override before installing the directory wrapper.
		binary := docker.Binary
		if binary == "" {
			binary = "docker"
		}
		data, err := exec.CommandContext(ctx, binary, "image", "inspect", "--format", "{{json .Config}}", c.Image).Output()
		if err != nil {
			return fmt.Errorf("could not inspect Lambda image %s: %w", c.Image, err)
		}
		var config struct{ Entrypoint, Cmd []string }
		if err := json.Unmarshal(data, &config); err != nil {
			return err
		}
		if len(c.Command) == 0 {
			c.Command = config.Entrypoint
		}
		if len(c.Args) == 0 {
			c.Args = config.Cmd
		}
	}
	if dir != "" {
		entry := c.Command
		if len(entry) == 0 && len(c.Args) == 0 {
			entry = []string{"/lambda-entrypoint.sh"}
		}
		c.Command = []string{"/bin/sh", "-c", `cd "$1" && shift && exec "$@"`, "lambda", dir}
		c.Args = append(append([]string{}, entry...), c.Args...)
	}
	return nil
}

type capture struct {
	mu     sync.Mutex
	data   []byte
	report chan struct{}
	// emit writes a line to the function's log stream, as if the container
	// printed it. It's set when the container is built.
	emit func(string)
	last time.Time // when the last line arrived, by the wall clock
}

// settle waits until no line has arrived for quiet, but no longer than limit.
// Docker delivers a container's output after the fact, so this is how a line
// the platform writes after an invocation lands behind the function's own.
func (c *capture) settle(quiet, limit time.Duration) {
	start := time.Now()
	for {
		c.mu.Lock()
		since := start
		if c.last.After(since) {
			since = c.last
		}
		c.mu.Unlock()
		if time.Since(since) >= quiet || time.Since(start) >= limit {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newCapture() *capture { return &capture{report: make(chan struct{}, 1)} }
func (c *capture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = nil
	select {
	case <-c.report:
	default:
	}
}
func (c *capture) append(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = time.Now()
	c.data = append(c.data, line...)
	c.data = append(c.data, '\n')
	if len(c.data) > 4096 {
		c.data = append([]byte(nil), c.data[len(c.data)-4096:]...)
	}
	if strings.HasPrefix(line, "REPORT RequestId:") {
		select {
		case c.report <- struct{}{}:
		default:
		}
	}
}
func (c *capture) tail() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.data)
}

type lineWriter struct {
	mu      sync.Mutex
	pending []byte
	emit    func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, p...)
	for {
		line, rest, ok := bytes.Cut(w.pending, []byte{'\n'})
		if !ok {
			break
		}
		w.emit(strings.TrimSuffix(string(line), "\r"))
		w.pending = rest
	}
	return len(p), nil
}

func (w *lineWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) != 0 {
		w.emit(string(w.pending))
		w.pending = nil
	}
	return nil
}

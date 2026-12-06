package workflows

// Callbacks and the Executions REST paths the Go gRPC client doesn't have:
// events.create_callback_endpoint makes a URL on the Workflows port, a
// request to it wakes events.await_callback, and the API lists a running
// execution's callbacks and its step entries.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxCallbackBody = 2 << 20

// callback is one endpoint of a running execution. A request that arrives
// while nothing waits is kept for the next await_callback.
type callback struct {
	name     string // .../executions/E/callbacks/ID
	method   string
	payloads []map[string]any
	waiters  []chan map[string]any
}

type callbacks struct {
	mu   sync.Mutex
	byID map[string]*callback // by full name
}

func (c *callbacks) create(execName, method string) *callback {
	cb := &callback{name: execName + "/callbacks/" + randomID(), method: method}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil {
		c.byID = map[string]*callback{}
	}
	c.byID[cb.name] = cb
	return cb
}

func (c *callbacks) get(name string) *callback {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byID[name]
}

// drop forgets an execution's callbacks when it ends.
func (c *callbacks) drop(execName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := range c.byID {
		if strings.HasPrefix(n, execName+"/callbacks/") {
			delete(c.byID, n)
		}
	}
}

// deliver hands a request to the first waiter, or keeps it.
func (c *callbacks) deliver(cb *callback, req map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(cb.waiters) > 0 {
		ch := cb.waiters[0]
		cb.waiters = cb.waiters[1:]
		ch <- req
		return
	}
	cb.payloads = append(cb.payloads, req)
}

// await takes the oldest request, or waits for one until the timeout on the
// clock runs out.
func (c *callbacks) await(ctx context.Context, cb *callback, timeout time.Duration, sleep func(context.Context, time.Duration) error) (any, error) {
	c.mu.Lock()
	if len(cb.payloads) > 0 {
		req := cb.payloads[0]
		cb.payloads = cb.payloads[1:]
		c.mu.Unlock()
		return req, nil
	}
	ch := make(chan map[string]any, 1)
	cb.waiters = append(cb.waiters, ch)
	c.mu.Unlock()

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	slept := make(chan error, 1)
	go func() { slept <- sleep(sctx, timeout) }()
	select {
	case req := <-ch:
		stop()
		<-slept
		return req, nil
	case err := <-slept:
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, w := range cb.waiters {
			if w == ch {
				cb.waiters = append(cb.waiters[:i], cb.waiters[i+1:]...)
				if err != nil {
					return nil, err
				}
				return nil, &wfError{val: map[string]any{"message": "TimeoutError: no request reached the callback within " + timeout.String(), "tags": []any{"TimeoutError"}}}
			}
		}
		// A request was delivered as the timeout fired: it wins.
		return <-ch, nil
	}
}

// requestMap is the request as events.await_callback returns it.
func requestMap(r *http.Request, body []byte, now time.Time) map[string]any {
	headers := map[string]any{}
	for k, v := range r.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ",")
	}
	query := map[string]any{}
	for k, v := range r.URL.Query() {
		if len(v) == 1 {
			query[k] = v[0]
		} else {
			l := make([]any, len(v))
			for i, e := range v {
				l[i] = e
			}
			query[k] = l
		}
	}
	var parsed any
	if len(body) > 0 {
		ct := r.Header.Get("Content-Type")
		switch {
		case strings.Contains(ct, "json"):
			if v, err := decodeJSON(body); err == nil {
				parsed = v
			} else {
				parsed = string(body)
			}
		case strings.HasPrefix(ct, "text/"):
			parsed = string(body)
		default:
			parsed = append([]byte(nil), body...)
		}
	}
	return map[string]any{
		"http_request":  map[string]any{"body": parsed, "headers": headers, "method": r.Method, "query": query, "url": r.URL.Path},
		"received_time": now.UTC().Format(time.RFC3339Nano),
		"type":          "HTTP",
	}
}

// ---- REST ----

var (
	callbackPath  = regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/]+)/callbacks(?:/([^/]+))?$`)
	stepEntryPath = regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+/executions/[^/]+)/stepEntries(?:/([^/]+))?$`)
)

func replyJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeStatus(w http.ResponseWriter, err error) {
	st, _ := status.FromError(err)
	code := map[codes.Code]int{codes.NotFound: 404, codes.InvalidArgument: 400, codes.FailedPrecondition: 400, codes.PermissionDenied: 403, codes.Unauthenticated: 401}[st.Code()]
	if code == 0 {
		code = 500
	}
	replyJSON(w, code, map[string]any{"error": map[string]any{"code": code, "message": st.Message(), "status": statusName(st.Code())}})
}

func statusName(code codes.Code) string {
	switch code {
	case codes.PermissionDenied:
		return "PERMISSION_DENIED"
	case codes.Unauthenticated:
		return "UNAUTHENTICATED"
	case codes.NotFound:
		return "NOT_FOUND"
	case codes.InvalidArgument:
		return "INVALID_ARGUMENT"
	case codes.FailedPrecondition:
		return "FAILED_PRECONDITION"
	default:
		return strings.ToUpper(code.String())
	}
}

// extraRoutes serves what the gRPC service doesn't: callbacks and step
// entries. It reports whether it handled the request.
func (s *Service) extraRoutes(w http.ResponseWriter, r *http.Request) bool {
	if m := executionCreatePath.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		s.createExecutionREST(w, r, m[1])
		return true
	}
	if m := callbackPath.FindStringSubmatch(r.URL.Path); m != nil {
		if m[2] == "" {
			if r.Method != http.MethodGet {
				return false
			}
			s.listCallbacks(w, r, m[1])
		} else {
			s.receiveCallback(w, r, m[1]+"/callbacks/"+m[2])
		}
		return true
	}
	if m := stepEntryPath.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodGet {
		s.getStepEntries(w, r, m[1], m[2])
		return true
	}
	return false
}

func (s *Service) receiveCallback(w http.ResponseWriter, r *http.Request, name string) {
	if guard := s.opts.CallbackGuard; guard != nil {
		parent, _, _ := strings.Cut(name, "/executions/")
		if err := guard.CheckHTTP(r, "workflows.callbacks.send", parent, []string{"workflows"}); err != nil {
			writeStatus(w, err.GRPC())
			return
		}
	}
	cb := s.callbacks.get(name)
	if cb == nil {
		writeStatus(w, status.Error(codes.NotFound, "Callback not found. It may belong to an execution that has ended."))
		return
	}
	if r.Method != cb.method {
		w.Header().Set("Allow", cb.method)
		replyJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": 405,
			"message": "This callback accepts " + cb.method + " requests, not " + r.Method + ".", "status": "METHOD_NOT_ALLOWED"}})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCallbackBody))
	if err != nil {
		writeStatus(w, status.Error(codes.InvalidArgument, "Couldn't read the request body: "+err.Error()))
		return
	}
	s.callbacks.deliver(cb, requestMap(r, body, s.opts.Now()))
	replyJSON(w, http.StatusOK, map[string]any{})
}

func (s *Service) listCallbacks(w http.ResponseWriter, r *http.Request, execName string) {
	n, err := parseExecName(execName)
	if err != nil {
		writeStatus(w, err)
		return
	}
	s.mu.Lock()
	_, _, err = s.executionLocked(n)
	s.mu.Unlock()
	if err != nil {
		writeStatus(w, err)
		return
	}
	s.callbacks.mu.Lock()
	var out []map[string]any
	for name, cb := range s.callbacks.byID {
		if !strings.HasPrefix(name, execName+"/callbacks/") {
			continue
		}
		payloads := []string{}
		for _, p := range cb.payloads {
			payloads = append(payloads, jsonString(p))
		}
		out = append(out, map[string]any{"name": name, "method": cb.method,
			"waiters": strconv.Itoa(len(cb.waiters)), "availablePayloads": payloads})
	}
	s.callbacks.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	items, next, err := page(out, pageSize(r), r.URL.Query().Get("pageToken"))
	if err != nil {
		writeStatus(w, err)
		return
	}
	resp := map[string]any{"callbacks": items}
	if next != "" {
		resp["nextPageToken"] = next
	}
	replyJSON(w, http.StatusOK, resp)
}

func pageSize(r *http.Request) int32 {
	n, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	return int32(n)
}

// stepEntriesOf is an execution's history: live from its machine while it
// runs, from the database after.
func (s *Service) stepEntriesOf(n execName) ([]StepEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, ex, err := s.executionLocked(n)
	if err != nil {
		return nil, err
	}
	if rn := s.running[ex.Name]; rn != nil {
		return rn.machine.History(), nil
	}
	var raw string
	if err := db.QueryRow(`SELECT spec FROM workflows_step_entries WHERE execution = ?`, ex.Name).Scan(&raw); err != nil {
		return nil, nil // none recorded
	}
	var out []StepEntry
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	linkEntries(out)
	return out, nil
}

func stepEntryJSON(execName string, e StepEntry) map[string]any {
	out := map[string]any{
		"navigationInfo": e.Navigation,
		"name":           execName + "/stepEntries/" + strconv.FormatInt(e.ID, 10),
		"entryId":        strconv.FormatInt(e.ID, 10),
		"createTime":     e.Created.UTC().Format(time.RFC3339Nano),
		"routine":        e.Routine, "step": e.Step, "stepType": e.Type, "state": e.State,
	}
	if !e.Updated.IsZero() {
		out["updateTime"] = e.Updated.UTC().Format(time.RFC3339Nano)
	}
	if e.Variables != "" {
		out["variableData"] = map[string]any{"variables": json.RawMessage(e.Variables)}
	}
	if e.Metadata != nil {
		out["stepEntryMetadata"] = e.Metadata
	}
	if e.Exception != "" {
		out["exception"] = map[string]any{"payload": e.Exception}
	}
	return out
}

func (s *Service) getStepEntries(w http.ResponseWriter, r *http.Request, execName, id string) {
	n, err := parseExecName(execName)
	if err != nil {
		writeStatus(w, err)
		return
	}
	entries, err := s.stepEntriesOf(n)
	if err != nil {
		writeStatus(w, err)
		return
	}
	if id != "" {
		for _, e := range entries {
			if strconv.FormatInt(e.ID, 10) == id {
				replyJSON(w, http.StatusOK, stepEntryJSON(execName, e))
				return
			}
		}
		writeStatus(w, status.Errorf(codes.NotFound, "Step entry %s not found in execution %s.", id, n.ID))
		return
	}
	q := r.URL.Query()
	if strings.HasPrefix(strings.TrimSpace(q.Get("orderBy")), "entryId desc") || strings.HasPrefix(strings.TrimSpace(q.Get("orderBy")), "entry_id desc") {
		for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
			entries[i], entries[j] = entries[j], entries[i]
		}
	}
	total := len(entries)
	if skip, _ := strconv.Atoi(q.Get("skip")); skip > 0 {
		if skip > len(entries) {
			skip = len(entries)
		}
		entries = entries[skip:]
	}
	items, next, err := page(entries, pageSize(r), q.Get("pageToken"))
	if err != nil {
		writeStatus(w, err)
		return
	}
	out := make([]map[string]any, len(items))
	for i, e := range items {
		out[i] = stepEntryJSON(execName, e)
	}
	resp := map[string]any{"stepEntries": out, "totalSize": total}
	if next != "" {
		resp["nextPageToken"] = next
	}
	replyJSON(w, http.StatusOK, resp)
}

// callbackBase is where callbacks are served: the Workflows port.
func (s *Service) callbackBase() (string, error) {
	base := s.opts.Endpoints["workflows"]
	if base == "" {
		return "", newErr("InternalError", "callbacks need the Workflows endpoint, and gcp-local doesn't know it")
	}
	return strings.TrimRight(base, "/"), nil
}

func (s *Service) callbackHooks(env *Env, n execName) {
	env.CreateCallback = func(method string) (string, error) {
		base, err := s.callbackBase()
		if err != nil {
			return "", err
		}
		cb := s.callbacks.create(n.String(), method)
		return base + "/v1/" + cb.name, nil
	}
	env.AwaitCallback = func(ctx context.Context, raw string, timeout time.Duration) (any, error) {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, newErr("ValueError", "events.await_callback: %q isn't a URL", raw)
		}
		cb := s.callbacks.get(strings.TrimPrefix(u.Path, "/v1/"))
		if cb == nil || !strings.HasPrefix(cb.name, n.String()+"/") {
			return nil, newErr("ValueError", "events.await_callback: %q isn't a callback of this execution. Create it with events.create_callback_endpoint first", raw)
		}
		sleep := s.opts.Sleep
		if sleep == nil {
			sleep = realSleep
		}
		return s.callbacks.await(ctx, cb, timeout, sleep)
	}
}

func realSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

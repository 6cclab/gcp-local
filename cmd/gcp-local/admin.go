package main

// Operations that need every service stopped: saving or restoring a
// snapshot, resetting a project, while gcp-local runs. Services hold
// SQLite handles, in-memory copies of what they stored, and containers that
// keep data in their own memory until they stop, so none can be swapped under
// a running service. Instead the start command stops the whole stack (every
// service flushes its state to disk on stop), runs the operation on the
// files, and starts the stack again on the same ports.
//
// The gateway serves the request:
//
//	POST /_gcp-local/admin/ops      {"kind":"save|restore|reset","project":…,"name":…}  → 202 {"id":N}
//	GET  /_gcp-local/admin/ops/N    → {"id":N,"state":"pending|done|failed",…}
//
// The gateway is stopped while the operation runs, so a client polls GET
// until the restarted stack answers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/hierarchy"
	"gcp-local/pkg/gcp/snapshot"
)

const adminPrefix = "/_gcp-local/admin/"

// Operation kinds.
const (
	opSave    = "save"
	opRestore = "restore"
	opReset   = "reset"
)

// opRequest is a requested operation.
type opRequest struct {
	Kind    string `json:"kind"`
	Project string `json:"project,omitempty"`
	Name    string `json:"name,omitempty"` // the snapshot, for save and restore
	All     bool   `json:"all,omitempty"`  // reset: every project. Explicit, so a missing project never means this.
}

// opResult is where an operation stands.
type opResult struct {
	ID       int            `json:"id"`
	State    string         `json:"state"` // pending, done or failed
	Error    string         `json:"error,omitempty"`
	Note     string         `json:"note,omitempty"`
	Snapshot *snapshot.Info `json:"snapshot,omitempty"`
}

// stackOps queues one operation at a time and hands it to the start command's
// loop, which runs it while the stack is down.
type stackOps struct {
	mu      sync.Mutex
	cfg     *gcplocal.Config
	cancel  context.CancelFunc // stops the stack that is running
	nextID  int
	pending *queued
	last    opResult
}

type queued struct {
	id  int
	req opRequest
}

// arm tells the queue which stack is running and how to stop it.
func (o *stackOps) arm(cfg *gcplocal.Config, cancel context.CancelFunc) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg, o.cancel = cfg, cancel
}

// take returns the queued operation, if any, and empties the queue.
func (o *stackOps) take() *queued {
	o.mu.Lock()
	defer o.mu.Unlock()
	q := o.pending
	o.pending = nil
	return q
}

// abandon drops the queued operation, if any, as failed.
func (o *stackOps) abandon(why string) {
	if q := o.take(); q != nil {
		o.finish(q, opResult{Error: why})
	}
}

func (o *stackOps) describe() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pending == nil {
		return ""
	}
	return o.pending.req.String()
}

func (r opRequest) String() string {
	switch r.Kind {
	case opSave:
		return "save snapshot " + r.Name
	case opRestore:
		return "restore snapshot " + r.Name
	}
	if r.All {
		return "reset every project"
	}
	return "reset project " + r.Project
}

// finish records how an operation ended.
func (o *stackOps) finish(q *queued, res opResult) {
	o.mu.Lock()
	defer o.mu.Unlock()
	res.ID, res.State = q.id, "done"
	if res.Error != "" {
		res.State = "failed"
	}
	o.last = res
}

// checkOp refuses a request that can't succeed, before the stack is stopped
// for it. A reset of a project without state is done without a restart: the
// note says so.
func checkOp(cfg *gcplocal.Config, req opRequest) (note string, err error) {
	switch req.Kind {
	case opSave:
		if err := snapshot.ValidateName(req.Name); err != nil {
			return "", err
		}
		if err := gcplocal.ValidateProjectID(req.Project); err != nil {
			return "", err
		}
		if _, err := os.Stat(gcplocal.ProjectDir(cfg.StateDir, req.Project)); err != nil {
			return "", fmt.Errorf("Project %s has no stored state. Create a resource in it first.", req.Project)
		}
	case opRestore:
		info, err := snapshot.Read(gcplocal.Home(), req.Name)
		if err != nil {
			return "", err
		}
		if req.Project != "" && req.Project != info.Project {
			return "", fmt.Errorf("Snapshot %s is of project %s, not %s.", req.Name, info.Project, req.Project)
		}
	case opReset:
		if req.All {
			if _, err := os.Stat(gcplocal.ProjectsDir(cfg.StateDir)); err != nil {
				return "No project has stored state. Nothing to delete.", nil
			}
			return "", nil
		}
		if err := gcplocal.ValidateProjectID(req.Project); err != nil {
			return "", err
		}
		if _, err := os.Stat(gcplocal.ProjectDir(cfg.StateDir, req.Project)); err != nil {
			return fmt.Sprintf("Project %s has no stored state. Nothing to delete.", req.Project), nil
		}
	default:
		return "", fmt.Errorf("Unknown operation %q. Use save, restore or reset.", req.Kind)
	}
	return "", nil
}

// applyOp runs an operation on the files, with the stack down.
func applyOp(ctx context.Context, cfg *gcplocal.Config, req opRequest) opResult {
	switch req.Kind {
	case opSave:
		info, err := snapshot.Save(gcplocal.Home(), cfg.StateDir, req.Project, req.Name, time.Now())
		return opResult{Snapshot: &info, Error: errText(err)}
	case opRestore:
		info, err := snapshot.Restore(gcplocal.Home(), cfg.StateDir, req.Name, req.Project)
		return opResult{Snapshot: &info, Error: errText(err)}
	default: // reset
		if req.All {
			if err := os.RemoveAll(gcplocal.ProjectsDir(cfg.StateDir)); err != nil {
				return opResult{Error: err.Error()}
			}
			if err := os.RemoveAll(hierarchy.Dir(cfg.StateDir)); err != nil {
				return opResult{Error: err.Error()}
			}
			removeFunctionImages(ctx, cfg.StateDir, "")
			return opResult{Note: "Deleted all state for every project."}
		}
		if err := os.RemoveAll(gcplocal.ProjectDir(cfg.StateDir, req.Project)); err != nil {
			return opResult{Error: err.Error()}
		}
		removeFunctionImages(ctx, cfg.StateDir, req.Project)
		return opResult{Note: "Deleted all state for project " + req.Project + "."}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// mount serves the admin API and passes everything else to next.
func (o *stackOps) mount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, adminPrefix)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		// These calls delete state. A web page must not be able to make them:
		// a cross-site request can't set a JSON content type without a
		// preflight (which this doesn't answer), and a DNS-rebinding page
		// sends another host name.
		if !loopbackHost(r.Host) {
			adminError(w, http.StatusForbidden, "The admin API answers only to localhost.")
			return
		}
		switch {
		case rest == "ops" && r.Method == http.MethodPost:
			o.serveRequest(w, r)
		case strings.HasPrefix(rest, "ops/") && r.Method == http.MethodGet:
			o.serveStatus(w, strings.TrimPrefix(rest, "ops/"))
		default:
			adminError(w, http.StatusNotFound, "No admin API at "+r.Method+" "+r.URL.Path+".")
		}
	})
}

func (o *stackOps) serveRequest(w http.ResponseWriter, r *http.Request) {
	if mt := strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]; strings.TrimSpace(mt) != "application/json" {
		adminError(w, http.StatusUnsupportedMediaType, "Send the request as application/json.")
		return
	}
	var req opRequest
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err := json.Unmarshal(body, &req); err != nil {
		adminError(w, http.StatusBadRequest, "The request isn't valid JSON: "+err.Error())
		return
	}
	o.mu.Lock()
	cfg, cancel := o.cfg, o.cancel
	o.mu.Unlock()
	if cfg == nil {
		adminError(w, http.StatusServiceUnavailable, "gcp-local is still starting. Try again in a moment.")
		return
	}
	note, err := checkOp(cfg, req)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	o.mu.Lock()
	if o.pending != nil {
		o.mu.Unlock()
		adminError(w, http.StatusConflict, "Another operation is already waiting for the stack to restart. Try again when it's done.")
		return
	}
	o.nextID++
	id := o.nextID
	if note != "" {
		o.last = opResult{ID: id, State: "done", Note: note}
		o.mu.Unlock()
		writeAdmin(w, http.StatusOK, o.last)
		return
	}
	o.pending = &queued{id: id, req: req}
	o.mu.Unlock()

	writeAdmin(w, http.StatusAccepted, opResult{ID: id, State: "pending"})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	cancel() // stops the stack; the start command's loop takes the operation
}

func (o *stackOps) serveStatus(w http.ResponseWriter, idText string) {
	id, err := strconv.Atoi(idText)
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case err != nil || id < 1 || id > o.nextID:
		adminError(w, http.StatusNotFound, "No operation "+idText+".")
	case o.last.ID == id:
		writeAdmin(w, http.StatusOK, o.last)
	default:
		writeAdmin(w, http.StatusOK, opResult{ID: id, State: "pending"})
	}
}

func writeAdmin(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func adminError(w http.ResponseWriter, code int, msg string) {
	writeAdmin(w, code, map[string]string{"error": msg})
}

// loopbackHost reports whether a Host header names this machine.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ---- The caller's side ----

// runStackOp runs an operation however gcp-local is running: while it is,
// through the gateway (which restarts the stack around it); while it isn't,
// directly on the files.
func runStackOp(ctx context.Context, cfg *gcplocal.Config, req opRequest) (opResult, error) {
	rs, err := readRunState()
	if err != nil {
		return opResult{}, fmt.Errorf("read %s: %w", runStatePath(), err)
	}
	if rs.running() {
		return liveOp(ctx, rs.URL("gateway"), req)
	}
	if _, err := checkOp(cfg, req); err != nil {
		return opResult{}, err
	}
	res := applyOp(ctx, cfg, req)
	if res.Error != "" {
		return opResult{}, errors.New(res.Error)
	}
	return res, nil
}

// restartGiveUp is how long a caller waits for a restarting stack to answer.
// It's a backstop: stopping waits for containers to stop.
const restartGiveUp = 3 * time.Minute

// liveOp asks the running stack to run req, and waits for the restarted
// stack to report the result.
func liveOp(ctx context.Context, gatewayURL string, req opRequest) (opResult, error) {
	if gatewayURL == "" {
		return opResult{}, errors.New("The gateway isn't running, and the stack's operations go through it.")
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	body, _ := json.Marshal(req)
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+adminPrefix+"ops", strings.NewReader(string(body)))
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := client.Do(httpReq)
	if err != nil {
		return opResult{}, err
	}
	first, err := readAdmin(res)
	if err != nil {
		return opResult{}, err
	}
	if first.State == "done" { // nothing to stop for
		return first, nil
	}
	downSince := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return opResult{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		// The ports may have changed with the restart (port_base 0).
		url := gatewayURL
		if rs, err := readRunState(); err == nil && rs != nil && rs.URL("gateway") != "" {
			url = rs.URL("gateway")
		}
		st, err := client.Get(url + adminPrefix + "ops/" + strconv.Itoa(first.ID))
		var got opResult
		if err == nil {
			got, err = readAdmin(st)
		}
		if err != nil {
			if downSince.IsZero() {
				downSince = time.Now()
			}
			if time.Since(downSince) > restartGiveUp {
				return opResult{}, fmt.Errorf("gcp-local didn't come back within %s. Look at the output of `gcp-local start`, then start it again. (%v)", restartGiveUp, err)
			}
			continue
		}
		downSince = time.Time{}
		switch got.State {
		case "done":
			return got, nil
		case "failed":
			return opResult{}, errors.New(got.Error)
		}
	}
}

// readAdmin decodes an admin response, turning an error body into an error.
func readAdmin(res *http.Response) (opResult, error) {
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out opResult // an error body has only the error field
	if err := json.Unmarshal(data, &out); err != nil {
		return opResult{}, fmt.Errorf("the gateway answered %d: %.200s", res.StatusCode, data)
	}
	if res.StatusCode >= 400 {
		return opResult{}, errors.New(out.Error)
	}
	return out, nil
}

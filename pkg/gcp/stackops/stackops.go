// Package stackops is the caller's side of gcp-local's stack operations:
// saving or restoring a snapshot and resetting a project, which need every
// service stopped. A running gcp-local takes them on its gateway, stops the
// stack, runs them on the files and starts again (cmd/stackyard/gcp/admin.go):
//
//	POST /_gcp-local/admin/ops      {"kind":"save|restore|reset","project":…,"name":…}  → 202 {"id":N}
//	GET  /_gcp-local/admin/ops/N    → {"id":N,"state":"pending|done|failed",…}
//
// Both binaries' MCP servers call it, so it lives outside the command.
package stackops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/snapshot"
)

// AdminPrefix is where the gateway serves the operations.
const AdminPrefix = "/_gcp-local/admin/"

// Operation kinds.
const (
	Save    = "save"
	Restore = "restore"
	Reset   = "reset"
)

// Request is a requested operation.
type Request struct {
	Kind    string `json:"kind"`
	Project string `json:"project,omitempty"`
	Name    string `json:"name,omitempty"` // the snapshot, for save and restore
	All     bool   `json:"all,omitempty"`  // reset: every project. Explicit, so a missing project never means this.
}

func (r Request) String() string {
	switch r.Kind {
	case Save:
		return "save snapshot " + r.Name
	case Restore:
		return "restore snapshot " + r.Name
	}
	if r.All {
		return "reset every project"
	}
	return "reset project " + r.Project
}

// Result is where an operation stands.
type Result struct {
	ID       int            `json:"id"`
	State    string         `json:"state"` // pending, done or failed
	Error    string         `json:"error,omitempty"`
	Note     string         `json:"note,omitempty"`
	Snapshot *snapshot.Info `json:"snapshot,omitempty"`
}

// RestartGiveUp is how long a caller waits for a restarting stack to answer.
// It's a backstop: stopping waits for containers to stop.
const RestartGiveUp = 3 * time.Minute

// Live asks the running stack at gatewayURL to run req, and waits for the
// restarted stack to report the result.
func Live(ctx context.Context, gatewayURL string, req Request) (Result, error) {
	if gatewayURL == "" {
		return Result{}, errors.New("The gateway isn't running, and the stack's operations go through it.")
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	body, _ := json.Marshal(req)
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+AdminPrefix+"ops", strings.NewReader(string(body)))
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := client.Do(httpReq)
	if err != nil {
		return Result{}, err
	}
	first, err := ReadAdmin(res)
	if err != nil {
		return Result{}, err
	}
	if first.State == "done" { // nothing to stop for
		return first, nil
	}
	downSince := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		// The ports may have changed with the restart (port_base 0).
		url := gatewayURL
		if rs, err := gcplocal.ReadRunState(); err == nil && rs != nil && rs.URL("gateway") != "" {
			url = rs.URL("gateway")
		}
		st, err := client.Get(url + AdminPrefix + "ops/" + strconv.Itoa(first.ID))
		var got Result
		if err == nil {
			got, err = ReadAdmin(st)
		}
		if err != nil {
			if downSince.IsZero() {
				downSince = time.Now()
			}
			if time.Since(downSince) > RestartGiveUp {
				return Result{}, fmt.Errorf("gcp-local didn't come back within %s. Look at the output of `stackyard gcp start`, then start it again. (%v)", RestartGiveUp, err)
			}
			continue
		}
		downSince = time.Time{}
		switch got.State {
		case "done":
			return got, nil
		case "failed":
			return Result{}, errors.New(got.Error)
		}
	}
}

// ReadAdmin decodes an admin response, turning an error body into an error.
func ReadAdmin(res *http.Response) (Result, error) {
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out Result // an error body has only the error field
	if err := json.Unmarshal(data, &out); err != nil {
		return Result{}, fmt.Errorf("the gateway answered %d: %.200s", res.StatusCode, data)
	}
	if res.StatusCode >= 400 {
		return Result{}, errors.New(out.Error)
	}
	return out, nil
}

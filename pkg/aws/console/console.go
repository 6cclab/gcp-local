// Package console is aws-local's console API, under /_aws-local/api/v1/. The
// app itself and what both consoles share is in pkg/console.
//
// Resources are read and changed through the services' own operations: `call`
// runs one with a JSON input exactly as an SDK call would (same validation,
// same code), as the account and region the app's scope names. The API adds
// what no operation has: the services and their health, the accounts, the
// catalog of resource types, counts for the overview, a log query across
// groups, the outgoing message outbox, what Terraform manages, and metrics.
package console

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iac"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/console"
)

// Prefix is where the console is served.
const Prefix = awslocal.ConsolePrefix

const apiPrefix = Prefix + "api/v1/"

// maxBody caps what `call` reads: an S3 upload from the console.
const maxBody = 64 << 20

//go:embed catalog.json
var catalogJSON []byte

// Console serves the UI and its API.
type Console struct {
	// Tables are the services' operations by signing name.
	Tables   map[string]*protocol.Table
	Outboxes []awslocal.Outbox
	// Services lists the services that are on, in the order they're shown.
	Services []string
	// URL is the edge's address, once it listens.
	URL func() string
	// StateDir holds the accounts; Home is where `stackyard aws terraform`
	// records the configurations it runs.
	StateDir, Home string
	DefaultRegion  string
	// Metrics, when set, samples containers and the state directory.
	Metrics *console.Metrics
	// UI is the built single-page app; nil serves the embedded one.
	UI fs.FS
}

// Handler serves the console's pages and API, and the app's files.
func (c *Console) Handler() http.Handler {
	return console.Mount(Prefix, http.HandlerFunc(c.serve), http.NotFoundHandler(), c.UI, false)
}

func (c *Console) serve(w http.ResponseWriter, r *http.Request) {
	rest, isAPI := strings.CutPrefix(r.URL.Path, apiPrefix)
	if !isAPI {
		console.ServeUI(w, r, c.UI, Prefix)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 3 && parts[0] == "call" {
		if r.Method != http.MethodPost {
			console.WriteError(w, http.StatusMethodNotAllowed, "Call an operation with POST.")
			return
		}
		c.call(w, r, parts[1], parts[2])
		return
	}
	if len(parts) == 5 && parts[0] == "accounts" && parts[2] == "regions" && parts[4] == "messages" {
		scope, err := c.scope(parts[1], parts[3])
		if err != nil {
			console.WriteError(w, http.StatusNotFound, err.Error())
			return
		}
		c.serveMessages(w, r, scope)
		return
	}
	if r.Method != http.MethodGet {
		console.WriteError(w, http.StatusMethodNotAllowed, "Use GET to read, POST to call an operation, or DELETE to clear messages.")
		return
	}
	switch {
	case rest == "services":
		console.WriteJSON(w, c.health())
	case rest == "clouds":
		(&console.Clouds{Self: "aws", SelfScopes: func() (any, error) { return c.accounts() }}).ServeHTTP(w, r)
	case rest == "accounts":
		c.serveAccounts(w)
	case rest == "catalog":
		w.Header().Set("Content-Type", "application/json")
		w.Write(catalogJSON)
	case rest == "terraform":
		resources, errs := console.ReadTerraform(c.Home, iac.StateFile)
		console.WriteJSON(w, map[string]any{"resources": resources, "errors": console.ErrStrings(errs)})
	case rest == "metrics":
		if c.Metrics == nil {
			console.WriteJSON(w, console.MetricsReport{})
			return
		}
		console.WriteJSON(w, c.Metrics.Report())
	case len(parts) == 5 && parts[0] == "accounts" && parts[2] == "regions" && (parts[4] == "summary" || parts[4] == "logs"):
		scope, err := c.scope(parts[1], parts[3])
		if err != nil {
			console.WriteError(w, http.StatusNotFound, err.Error())
			return
		}
		if parts[4] == "summary" {
			console.WriteJSON(w, c.Summary(r.Context(), scope))
		} else {
			c.serveLogs(w, r, scope)
		}
	default:
		console.WriteError(w, http.StatusNotFound, "No console API at "+r.URL.Path+".")
	}
}

// Scope is the account and region a request acts in.
type Scope struct{ Account, Region string }

// scope validates an account and a region; empty ones are the defaults.
func (c *Console) scope(account, region string) (Scope, error) {
	if account == "" {
		account = awslocal.DefaultAccount
	}
	if region == "" {
		region = c.DefaultRegion
	}
	if !awslocal.ValidAccount(account) {
		return Scope{}, fmt.Errorf("%q isn't a 12-digit account ID.", account)
	}
	if !awslocal.ValidRegion(region) {
		return Scope{}, fmt.Errorf("%q isn't a region name, like us-east-1.", region)
	}
	return Scope{account, region}, nil
}

// ctx carries the scope as the caller: the account's root, as an SDK signing
// with that account's ID as its access key acts.
func (s Scope) caller() protocol.Caller {
	return protocol.Caller{Account: s.Account, Region: s.Region, Arn: "arn:aws:iam::" + s.Account + ":root", UserID: s.Account}
}

// health lists the services that are on. They all run on the edge, so they
// answer together; the pid is aws-local's.
func (c *Console) health() []console.ServiceHealth {
	url := ""
	if c.URL != nil {
		url = c.URL()
	}
	out := make([]console.ServiceHealth, 0, len(c.Services))
	for _, name := range c.Services {
		out = append(out, console.ServiceHealth{Name: name, URL: url, Status: "ok", PID: os.Getpid()})
	}
	return out
}

func (c *Console) serveAccounts(w http.ResponseWriter) {
	v, err := c.accounts()
	if err != nil {
		console.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	console.WriteJSON(w, v)
}

// accounts lists the accounts with state, and the default one, which is
// listed even before it has any.
func (c *Console) accounts() (map[string]any, error) {
	accounts, err := awslocal.ListAccounts(c.StateDir)
	if err != nil {
		return nil, err
	}
	if !console.Contains(accounts, awslocal.DefaultAccount) {
		accounts = append(accounts, awslocal.DefaultAccount)
	}
	sort.Strings(accounts)
	return map[string]any{"accounts": accounts, "defaultAccount": awslocal.DefaultAccount, "defaultRegion": c.DefaultRegion}, nil
}

// call runs one operation of a service with the request's JSON body as its
// input, as the account and region in the query (the defaults without them).
func (c *Console) call(w http.ResponseWriter, r *http.Request, service, op string) {
	scope, err := c.scope(r.URL.Query().Get("account"), r.URL.Query().Get("region"))
	if err != nil {
		console.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		console.WriteError(w, http.StatusRequestEntityTooLarge, "The request is too large for the console: "+err.Error())
		return
	}
	if service == "lambda" && op == "DeleteLayerVersion" {
		body = layerDeleteForConsole(body)
	}
	var ecsMember string
	if service == "ecs" {
		body, ecsMember = ecsDescribeInput(op, body)
	}
	out, perr := c.run(r.Context(), scope, service, op, body)
	if perr != nil {
		writeAWSError(w, perr)
		return
	}
	if ecsMember != "" {
		out, perr = ecsDescribeOutput(ecsMember, out)
		if perr != nil {
			writeAWSError(w, perr)
			return
		}
	}
	if service == "lambda" && op == "ListLayers" {
		out, err = layerListForConsole(out)
		if err != nil {
			console.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

// run is the console's one way into a service: the operation in the
// service's Table, with a JSON input, as the scope's root.
func (c *Console) run(ctx context.Context, scope Scope, service, op string, body []byte) ([]byte, *protocol.Error) {
	t, ok := c.Tables[service]
	if !ok {
		return nil, protocol.Errorf(http.StatusNotFound, "ServiceNotRunning", "aws-local isn't running %s.", service)
	}
	out, err := t.CallJSON(protocol.WithCaller(ctx, scope.caller()), op, body)
	if err != nil {
		return nil, protocol.AsError(err)
	}
	return out, nil
}

// writeAWSError answers with the error's message, in the console's error
// shape, and its code beside it.
func writeAWSError(w http.ResponseWriter, e *protocol.Error) {
	msg := e.Message
	if msg == "" {
		msg = e.Code
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": e.Status, "status": e.Code, "message": msg}})
}

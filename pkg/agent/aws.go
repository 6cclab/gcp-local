package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/local"
)

// AWS is aws-local, as the MCP server sees it.
type AWS struct {
	// ConfigPath is aws-local's config file.
	ConfigPath string
}

var errAWSDown = errors.New("aws-local isn't running. Start it with `stackyard aws start`.")

func (a *AWS) config() (*awslocal.Config, error) { return awslocal.LoadConfig(a.ConfigPath) }

// running returns the run state of a live aws-local, or an error that says
// it isn't running.
func (a *AWS) running() (*local.RunState, error) {
	rs, err := awslocal.ReadRunState()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", awslocal.RunStatePath(), err)
	}
	if !awslocal.Running(rs) {
		return nil, errAWSDown
	}
	return rs, nil
}

// scope fills in the default account and region, and checks them.
func (a *AWS) scope(account, region string) (string, string, error) {
	cfg, err := a.config()
	if err != nil {
		return "", "", err
	}
	if account == "" {
		account = awslocal.DefaultAccount
	}
	if region == "" {
		region = cfg.DefaultRegion
	}
	if !awslocal.ValidAccount(account) {
		return "", "", fmt.Errorf("%q isn't a 12-digit account ID.", account)
	}
	if !awslocal.ValidRegion(region) {
		return "", "", fmt.Errorf("%q isn't a region name, like us-east-1.", region)
	}
	return account, region, nil
}

// target is a running aws-local's edge and a checked scope in it.
type target struct{ base, account, region string }

// path is a scope's part of the console API.
func (t target) path(rest string) string {
	return awslocal.ConsolePrefix + "api/v1/accounts/" + t.account + "/regions/" + t.region + "/" + rest
}

func (a *AWS) target(account, region string) (target, error) {
	account, region, err := a.scope(account, region)
	if err != nil {
		return target{}, err
	}
	rs, err := a.running()
	if err != nil {
		return target{}, err
	}
	return target{rs.URL(awslocal.EdgeService), account, region}, nil
}

// Status says whether aws-local runs, its defaults and its services.
func (a *AWS) Status(ctx context.Context) (map[string]any, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	out := map[string]any{"running": false, "default_account": awslocal.DefaultAccount, "default_region": cfg.DefaultRegion, "state_dir": cfg.StateDir, "start": "stackyard aws start"}
	rs, err := a.running()
	if err != nil {
		return out, nil
	}
	edge := rs.URL(awslocal.EdgeService)
	var services []console.ServiceHealth
	if err := getJSON(ctx, edge, awslocal.ConsolePrefix+"api/v1/services", nil, &services); err != nil {
		return nil, err
	}
	delete(out, "start")
	out["running"], out["pid"], out["endpoint"], out["console"], out["services"] = true, rs.PID, edge, edge+awslocal.ConsolePrefix, services
	return out, nil
}

// Scopes are the accounts with state, and the default account (listed even
// before it has any) and region.
func (a *AWS) Scopes() (map[string]any, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	accounts, err := awslocal.ListAccounts(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if !console.Contains(accounts, awslocal.DefaultAccount) {
		accounts = append(accounts, awslocal.DefaultAccount)
	}
	sort.Strings(accounts)
	return map[string]any{"accounts": accounts, "default_account": awslocal.DefaultAccount, "default_region": cfg.DefaultRegion}, nil
}

// Summary is how many resources each service holds in a scope. With a
// service named, it's that service's resources instead: the first page of
// each top-level type, read through the console's catalog and its call
// endpoint, which run the same operations an SDK call does.
func (a *AWS) Summary(ctx context.Context, account, region, service string) (map[string]any, error) {
	t, err := a.target(account, region)
	if err != nil {
		return nil, err
	}
	if service == "" {
		var sum struct {
			Counts map[string]int    `json:"counts"`
			Errors map[string]string `json:"errors"`
		}
		if err := getJSON(ctx, t.base, t.path("summary"), nil, &sum); err != nil {
			return nil, err
		}
		out := map[string]any{}
		for svc, n := range sum.Counts {
			out[svc] = map[string]any{"count": n}
		}
		for svc, e := range sum.Errors {
			out[svc] = map[string]any{"error": e}
		}
		return out, nil
	}
	var cat struct {
		Services []struct {
			Name  string `json:"name"`
			Types []struct {
				Key     string `json:"key"`
				Parent  string `json:"parent"`
				Items   string `json:"items"`
				Methods map[string]struct {
					Op       string          `json:"op"`
					Defaults json.RawMessage `json:"defaults"`
				} `json:"methods"`
			} `json:"types"`
		} `json:"services"`
	}
	if err := getJSON(ctx, t.base, awslocal.ConsolePrefix+"api/v1/catalog", nil, &cat); err != nil {
		return nil, err
	}
	var names []string
	for _, s := range cat.Services {
		names = append(names, s.Name)
		if !strings.EqualFold(s.Name, service) {
			continue
		}
		types := map[string]any{}
		for _, ty := range s.Types {
			list, ok := ty.Methods["list"]
			if !ok || ty.Parent != "" {
				continue
			}
			in := list.Defaults
			if len(in) == 0 {
				in = json.RawMessage("{}")
			}
			var page map[string]json.RawMessage
			if err := a.call(ctx, t, s.Name, list.Op, in, &page); err != nil {
				types[ty.Key] = map[string]string{"error": err.Error()}
				continue
			}
			items := page[ty.Items]
			if len(items) == 0 {
				items = json.RawMessage("[]")
			}
			types[ty.Key] = items
		}
		return map[string]any{s.Name: types}, nil
	}
	sort.Strings(names)
	return nil, fmt.Errorf("aws-local has no service %q. Services: %s.", service, strings.Join(names, ", "))
}

// call runs one operation through the console's call endpoint.
func (a *AWS) call(ctx context.Context, t target, service, op string, in json.RawMessage, out any) error {
	q := url.Values{"account": {t.account}, "region": {t.region}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+awslocal.ConsolePrefix+"api/v1/call/"+service+"/"+op+"?"+q.Encode(), bytes.NewReader(in))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return doJSON(req, out)
}

// Logs are the newest CloudWatch Logs events in a scope, across log groups
// or in one.
func (a *AWS) Logs(ctx context.Context, account, region, group, filter string, limit int) (any, error) {
	t, err := a.target(account, region)
	if err != nil {
		return nil, err
	}
	q := url.Values{"limit": {fmt.Sprint(limit)}}
	if group != "" {
		q.Set("group", group)
	}
	if filter != "" {
		q.Set("filter", filter)
	}
	var out struct {
		Entries []json.RawMessage `json:"entries"`
		Groups  int               `json:"groups"`
	}
	if err := getJSON(ctx, t.base, t.path("logs"), q, &out); err != nil {
		return nil, err
	}
	if out.Entries == nil {
		out.Entries = []json.RawMessage{}
	}
	return map[string]any{"filter": filter, "groups_read": out.Groups, "entries": out.Entries}, nil
}

// Outbox is the messages aws-local recorded instead of sending, newest
// first, filtered by exact service, kind and recipient.
func (a *AWS) Outbox(ctx context.Context, account, region, service, kind, to string) (any, error) {
	t, err := a.target(account, region)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	for k, v := range map[string]string{"service": service, "kind": kind, "to": to} {
		if v != "" {
			q.Set(k, v)
		}
	}
	var out []json.RawMessage
	if err := getJSON(ctx, t.base, t.path("messages"), q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []json.RawMessage{}
	}
	return map[string]any{"messages": out}, nil
}

// Env is what `stackyard aws env` prints, as name and value pairs.
func (a *AWS) Env() ([][2]string, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	rs, err := a.running()
	if err != nil {
		return nil, err
	}
	return awslocal.EnvVars(cfg, rs.URL(awslocal.EdgeService))
}

// Reset deletes an account's state. It refuses while aws-local runs, as
// `stackyard aws reset` does.
func (a *AWS) Reset(account string) (string, error) {
	cfg, err := a.config()
	if err != nil {
		return "", err
	}
	if account == "" {
		account = awslocal.DefaultAccount
	}
	return awslocal.Reset(cfg.StateDir, account)
}

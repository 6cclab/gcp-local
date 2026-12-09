package console

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"

	"github.com/6cclab/stackyard/pkg/console"
)

// LogEntry is one event of a log group, as the Logs page lists it.
type LogEntry struct {
	Group     string `json:"group"`
	Stream    string `json:"stream"`
	Timestamp int64  `json:"timestamp"` // milliseconds since the epoch
	Message   string `json:"message"`
	ID        string `json:"id"`
}

// defaultLogLimit is how many events a query returns without a limit.
const defaultLogLimit = 200

// maxLogEvents is the most events read from one group for a query.
const maxLogEvents = 10000

// serveLogs answers GET .../logs?filter=PATTERN&since=MILLIS&group=NAME&limit=N:
// the events across the scope's log groups (or one) that match a CloudWatch
// Logs filter pattern, newest first. Each group is read through the logs
// service's FilterLogEvents, as `aws logs filter-log-events` does.
func (c *Console) serveLogs(w http.ResponseWriter, r *http.Request, scope Scope) {
	q := r.URL.Query()
	limit := defaultLogLimit
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 10000 {
		limit = n
	}
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	groups := []string{q.Get("group")}
	if groups[0] == "" {
		var err error
		if groups, err = c.logGroups(r.Context(), scope); err != nil {
			console.WriteError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	entries := []LogEntry{}
	var firstErr *errAt
	failed := 0
	for _, g := range groups {
		es, err := c.filterEvents(r.Context(), scope, g, q.Get("filter"), since)
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = &errAt{g, err}
			}
			continue
		}
		entries = append(entries, es...)
	}
	// Every group failing the same way is the query's fault (a pattern that
	// doesn't parse), not the groups'.
	if firstErr != nil && failed == len(groups) {
		console.WriteError(w, http.StatusBadRequest, firstErr.err.Error())
		return
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp > entries[j].Timestamp })
	if len(entries) > limit {
		entries = entries[:limit]
	}
	console.WriteJSON(w, map[string]any{"entries": entries, "groups": len(groups)})
}

type errAt struct {
	group string
	err   error
}

// logGroups lists the names of the scope's log groups.
func (c *Console) logGroups(ctx context.Context, scope Scope) ([]string, error) {
	var names []string
	token := ""
	for range maxListPages {
		in := map[string]any{}
		if token != "" {
			in["nextToken"] = token
		}
		body, _ := json.Marshal(in)
		raw, err := c.run(ctx, scope, "logs", "DescribeLogGroups", body)
		if err != nil {
			return nil, err
		}
		var page struct {
			LogGroups []struct {
				Name string `json:"logGroupName"`
			} `json:"logGroups"`
			NextToken string `json:"nextToken"`
		}
		json.Unmarshal(raw, &page)
		for _, g := range page.LogGroups {
			names = append(names, g.Name)
		}
		if page.NextToken == "" {
			break
		}
		token = page.NextToken
	}
	return names, nil
}

// filterEvents reads a group's matching events, up to maxLogEvents: the service
// gives them oldest first, so reading them all is how the newest are found.
func (c *Console) filterEvents(ctx context.Context, scope Scope, group, pattern string, since int64) ([]LogEntry, error) {
	var out []LogEntry
	token := ""
	for len(out) < maxLogEvents {
		in := map[string]any{"logGroupName": group, "limit": min(maxLogEvents-len(out), 10000)}
		if pattern != "" {
			in["filterPattern"] = pattern
		}
		if since > 0 {
			in["startTime"] = since
		}
		if token != "" {
			in["nextToken"] = token
		}
		body, _ := json.Marshal(in)
		raw, err := c.run(ctx, scope, "logs", "FilterLogEvents", body)
		if err != nil {
			return nil, err
		}
		var page struct {
			Events []struct {
				LogStreamName string `json:"logStreamName"`
				Timestamp     int64  `json:"timestamp"`
				Message       string `json:"message"`
				EventID       string `json:"eventId"`
			} `json:"events"`
			NextToken string `json:"nextToken"`
		}
		json.Unmarshal(raw, &page)
		for _, e := range page.Events {
			out = append(out, LogEntry{Group: group, Stream: e.LogStreamName, Timestamp: e.Timestamp, Message: e.Message, ID: e.EventID})
		}
		if page.NextToken == "" || len(page.Events) == 0 {
			break
		}
		token = page.NextToken
	}
	return out, nil
}

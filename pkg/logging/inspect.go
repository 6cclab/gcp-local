package logging

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/status"
)

// LogSummary describes a log for the dashboard.
type LogSummary struct {
	ID      string
	Entries int
	Latest  time.Time
}

// Summaries lists a project's logs, with how many entries each has.
func (s *Service) Summaries(project string) []LogSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil
	}
	rows, err := db.Query(`SELECT log_name, COUNT(*), MAX(ts) FROM logging_entries GROUP BY log_name ORDER BY log_name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LogSummary
	for rows.Next() {
		var name string
		var n int
		var latest int64
		rows.Scan(&name, &n, &latest)
		id := name[strings.Index(name, "/logs/")+len("/logs/"):]
		if u, err := url.PathUnescape(id); err == nil {
			id = u
		}
		out = append(out, LogSummary{ID: id, Entries: n, Latest: time.Unix(0, latest)})
	}
	return out
}

// EntryRow is a log entry for the dashboard.
type EntryRow struct {
	Time           time.Time
	Severity, Log  string
	Resource, Text string
}

// Recent returns a project's newest entries that match a filter, newest
// first.
func (s *Service) Recent(project, filter string, n int) ([]EntryRow, error) {
	resp, err := s.ListLogEntries(context.Background(), &loggingpb.ListLogEntriesRequest{
		ResourceNames: []string{"projects/" + project}, Filter: filter, OrderBy: "timestamp desc", PageSize: int32(n)})
	if err != nil {
		return nil, status.Convert(err).Err()
	}
	var out []EntryRow
	for _, e := range resp.Entries {
		_, id, _ := parseLogName(e.LogName)
		r := EntryRow{Time: e.Timestamp.AsTime(), Severity: e.Severity.String(), Log: id, Resource: e.GetResource().GetType()}
		for _, k := range []string{"service_name", "job_name", "function_name", "bucket_name", "topic_id"} {
			if v := e.GetResource().GetLabels()[k]; v != "" {
				r.Resource += " " + v
				break
			}
		}
		switch p := e.Payload.(type) {
		case *loggingpb.LogEntry_TextPayload:
			r.Text = p.TextPayload
		case *loggingpb.LogEntry_JsonPayload:
			if msg := p.JsonPayload.GetFields()["message"].GetStringValue(); msg != "" {
				r.Text = msg
			} else {
				b, _ := json.Marshal(p.JsonPayload.AsMap())
				r.Text = string(b)
			}
		case *loggingpb.LogEntry_ProtoPayload:
			r.Text = p.ProtoPayload.GetTypeUrl()
		}
		if r.Text == "" && e.HttpRequest != nil {
			r.Text = e.HttpRequest.RequestMethod + " " + e.HttpRequest.RequestUrl
		}
		out = append(out, r)
	}
	return out, nil
}

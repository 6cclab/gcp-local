package logs

import (
	"strings"
	"testing"
)

func TestQueryRun(t *testing.T) {
	recs := []Record{
		{Timestamp: 1000, Message: "started", Stream: "a", Group: "g", Account: "1"},
		{Timestamp: 2000, Message: "ERROR disk full", Stream: "a", Group: "g", Account: "1"},
		{Timestamp: 3000, Message: `{"level":"error","code":500,"req":{"id":"r1"}}`, Stream: "b", Group: "g", Account: "1"},
		{Timestamp: 4000, Message: "error again", Stream: "b", Group: "g", Account: "1"},
	}
	cases := []struct {
		name, query string
		want        []string // messages (or first field values), in order
	}{
		{"default is newest first", "fields @message", []string{"error again", `{"level":"error","code":500,"req":{"id":"r1"}}`, "ERROR disk full", "started"}},
		{"sort asc", "fields @message | sort @timestamp asc", []string{"started", "ERROR disk full", `{"level":"error","code":500,"req":{"id":"r1"}}`, "error again"}},
		{"like regex", "fields @message | filter @message like /ERROR/ | sort @timestamp asc", []string{"ERROR disk full"}},
		{"like regex ignore case", "fields @message | filter @message like /error/i | sort @timestamp asc", []string{"ERROR disk full", `{"level":"error","code":500,"req":{"id":"r1"}}`, "error again"}},
		{"like text", `fields @message | filter @message like "again"`, []string{"error again"}},
		{"not like", `fields @message | filter @message not like /error/i | sort @timestamp asc`, []string{"started"}},
		{"regex with a pipe", `fields @message | filter @message like /started|disk/ | sort @timestamp asc`, []string{"started", "ERROR disk full"}},
		{"equals on a json field", `fields @message | filter level = "error"`, []string{`{"level":"error","code":500,"req":{"id":"r1"}}`}},
		{"number on a json field", `fields code | filter code >= 500`, []string{"500"}},
		{"nested json field", `fields req.id | filter code > 1`, []string{"r1"}},
		{"stream", `fields @message | filter @logStream = "b" | sort @timestamp asc`, []string{`{"level":"error","code":500,"req":{"id":"r1"}}`, "error again"}},
		{"limit", "fields @message | sort @timestamp asc | limit 2", []string{"started", "ERROR disk full"}},
		{"filters chain", `fields @message | filter @message like /error/i | filter @logStream = "a"`, []string{"ERROR disk full"}},
		{"sort by json field", `fields code | filter code > 0 | sort code desc`, []string{"500"}},
		{"timestamp bound", `fields @message | filter @timestamp > 2500 | sort @timestamp asc`, []string{`{"level":"error","code":500,"req":{"id":"r1"}}`, "error again"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, row := range q.Run(recs) {
				got = append(got, row[0].Value)
			}
			if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("rows = %q, want %q", got, c.want)
			}
		})
	}
}

func TestQueryDefaultsAndPtr(t *testing.T) {
	q, err := ParseQuery("limit 1")
	if err != nil {
		t.Fatal(err)
	}
	rows := q.Run([]Record{{Timestamp: 1767528000000, Message: "m", Stream: "s", Account: "1"}})
	if len(rows) != 1 || len(rows[0]) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0][0] != (ResultField{"@timestamp", "2026-01-04 12:00:00.000"}) || rows[0][1] != (ResultField{"@message", "m"}) || rows[0][2].Field != "@ptr" {
		t.Errorf("row = %+v", rows[0])
	}
}

func TestQueryErrors(t *testing.T) {
	for query, want := range map[string]string{
		"":                          "empty",
		"stats count(*) by bin(5m)": `"stats"`,
		"fields @message | parse x": `"parse"`,
		"filter @message":           "operator",
		"filter @message like /x":   "closed",
		"filter @message like /(/":  "isn't valid",
		"filter @message like 5":    "like needs",
		"sort @timestamp sideways":  "asc or desc",
		"limit ten":                 "positive number",
		"filter code > abc":         "number",
	} {
		_, err := ParseQuery(query)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseQuery(%q) error = %v, want one containing %q", query, err, want)
		}
	}
}

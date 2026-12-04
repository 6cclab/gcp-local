package logs

import (
	"math"
	"reflect"
	"slices"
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
		"":                             "empty",
		"stats missing(x)":             "missing",
		"stats count(*) by bin(0m)":    "bin",
		"stats pct(x, 101)":            "pct",
		"fields mystery(1)":            "mystery",
		"fields trim()":                "trim",
		"fields concat(a, b":           "concat",
		`parse @message "a=*" as a, b`: "wildcard",
		"parse @message /unclosed":     "closed",
		"dedup a | sort a":             "dedup",
		"display":                      "display",
		"anomaly x":                    "anomaly",
		"fields @message | parse x":    "parse",
		"filter @message":              "operator",
		"filter @message like /x":      "closed",
		"filter @message like /(/":     "isn't valid",
		"filter @message like 5":       "like needs",
		"sort @timestamp sideways":     "asc or desc",
		"limit ten":                    "positive number",
		"filter code > abc":            "number",
	} {
		_, err := ParseQuery(query)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseQuery(%q) error = %v, want one containing %q", query, err, want)
		}
	}
}

// bin names each bucket by its start, and keeps periods longer than one
// unit (90m is 90 minutes, not an hour).
func TestBinTruncates(t *testing.T) {
	recs := []Record{{Timestamp: 59_000, Message: "a"}, {Timestamp: 100 * 60_000, Message: "b"}}
	for query, want := range map[string][]string{
		"stats count(*) by bin(1m)":  {"1970-01-01 00:00:00.000", "1970-01-01 01:40:00.000"},
		"stats count(*) by bin(90m)": {"1970-01-01 00:00:00.000", "1970-01-01 01:30:00.000"},
	} {
		q, err := ParseQuery(query + " | sort count(*) desc")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range q.Run(recs) {
			got = append(got, row[0].Value)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", query, got, want)
		}
	}
}

func TestQueryCommands(t *testing.T) {
	records := []Record{
		{Timestamp: 1000, Message: "user=Ana action=read"},
		{Timestamp: 2000, Message: "user=Ana action=write"},
		{Timestamp: 3000, Message: "user=Bob action=write"},
		{Timestamp: 4000, Message: "unmatched"},
		{Timestamp: 5000, Message: "unmatched"},
		{Timestamp: 72000, Message: "user=Bob action=write"},
	}
	cases := []struct {
		name, query string
		want        [][]ResultField
		matched     int
	}{
		{"glob then filter", `parse @message "user=* action=*" as user, action | filter action = "read" | display user, action`,
			[][]ResultField{{{"user", "Ana"}, {"action", "read"}}}, 1},
		{"regex alternation and optional capture", `parse /user=(?<user>Ana|Bob)(?: action=(?<action>read))?/ | filter ispresent(user) | display user, action | sort @timestamp asc | limit 2`,
			[][]ResultField{{{"user", "Ana"}, {"action", "read"}}, {{"user", "Ana"}}}, 4},
		{"parse keeps nonmatching events", `parse /user=(?<user>\S+)/ | display user | limit 2`,
			[][]ResultField{{{"user", "Bob"}}, {}}, 6},
		{"sort then dedup retains nulls", `parse "user=* action=*" as user, action | display user, action, @timestamp | sort @timestamp asc | dedup user, action`,
			[][]ResultField{
				{{"user", "Ana"}, {"action", "read"}, {"@timestamp", formatTimestamp(1000)}},
				{{"user", "Ana"}, {"action", "write"}, {"@timestamp", formatTimestamp(2000)}},
				{{"user", "Bob"}, {"action", "write"}, {"@timestamp", formatTimestamp(3000)}},
				{{"@timestamp", formatTimestamp(4000)}},
				{{"@timestamp", formatTimestamp(5000)}},
			}, 6},
		{"dedup defaults to newest", `parse "user=* action=*" as user, action | display user, @timestamp | dedup user | limit 1`,
			[][]ResultField{{{"user", "Bob"}, {"@timestamp", formatTimestamp(72000)}}}, 6},
		{"last display wins without hiding inputs", `fields @timestamp | display @log | fields toupper(@message) as msg | display msg | limit 1`,
			[][]ResultField{{{"msg", "USER=BOB ACTION=WRITE"}}}, 6},
		{"fields accumulate", `fields @timestamp | fields @message | limit 1`,
			[][]ResultField{{{"@timestamp", formatTimestamp(72000)}, {"@message", "user=Bob action=write"}}}, 6},
		{"parse filter bin sort limit", `parse @message "user=* action=*" as user, action
  | filter action = "write"
  | stats count(*) by bin(1m)
  | sort count(*) desc | limit 1`,
			[][]ResultField{{{"bin(1m)", "1970-01-01 00:00:00.000"}, {"count(*)", "2"}}}, 3},
		{"multiple keys and poststats filter", `parse "user=* action=*" as user, action
  | filter ispresent(user)
  | stats count(*) as hits by user as who, action | filter hits > 1 | sort who asc`,
			[][]ResultField{{{"who", "Bob"}, {"action", "write"}, {"hits", "2"}}}, 4},
		{"poststats filter removes every group", `stats count(*) as n by @message | filter n > 9`, [][]ResultField{}, 6},
		{"event filter removes every event", `filter @timestamp < 0 | stats count(*)`, [][]ResultField{{{"count(*)", "0"}}}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			got, matched := q.run(records)
			for i, row := range got {
				if len(row) > 0 && row[len(row)-1].Field == "@ptr" {
					if strings.Contains(tc.query, "stats") {
						t.Fatalf("stats returned an event pointer in %v", row)
					}
					got[i] = row[:len(row)-1]
				}
			}
			if !reflect.DeepEqual(got, tc.want) || matched != tc.matched {
				t.Errorf("rows = %v, matched = %d, want %v and %d", got, matched, tc.want, tc.matched)
			}
		})
	}
}

func TestQueryFunctions(t *testing.T) {
	records := []Record{
		{Timestamp: 1000, Message: `{"n":2,"a":" Éa ","b":"END","empty":"","label":"old"}`},
		{Timestamp: 2000, Message: `{"n":2,"label":"middle"}`},
		{Timestamp: 3000, Message: `{"n":2,"label":"middle"}`},
		{Timestamp: 4000, Message: `{"n":6,"label":"new"}`},
		{Timestamp: 5000, Message: `{"n":null}`},
	}
	for _, tc := range []struct{ query, field, value string }{
		{`fields concat(trim(a), ",|", tolower(b)) as out`, "out", "Éa,|end"},
		{`fields strlen(trim(a)) as out`, "out", "2"},
		{`fields toupper(trim(a)) as out`, "out", "ÉA"},
		{`fields trim('xyValuexy', 'xy') as out`, "out", "Value"},
		{`fields ispresent(empty) as out`, "out", "true"},
		{`fields isPresent(missing) as out`, "out", "false"},
		{`fields coalesce(missing, empty, b) as out`, "out", ""},
		{`fields coalesce(missing, b) as out`, "out", "END"},
		{`fields (n+6)*-2 / 4 - 1 as out`, "out", "-5"},
		{`fields n+6*2 as out`, "out", "14"},
		{`fields fromMillis(4321) as out`, "out", "1970-01-01 00:00:04.321"},
		{`fields toMillis(@timestamp) as out`, "out", "1000"},
		{`fields toMillis(fromMillis(4321)) as out`, "out", "4321"},
		{`fields tolower(b) as lower | filter lower = "end" | display lower`, "lower", "end"},
		{`stats count(*)`, "count(*)", "5"},
		{`stats count()`, "count()", "5"},
		{`stats count(n)`, "count(n)", "4"},
		{`stats count_distinct(n)`, "count_distinct(n)", "2"},
		{`stats countDistinct(n) as distinct`, "distinct", "2"},
		{`stats sum(n) as total`, "total", "12"},
		{`stats avg(n)`, "avg(n)", "3"},
		{`stats min(n)`, "min(n)", "2"},
		{`stats max(n)`, "max(n)", "6"},
		{`stats max(label)`, "max(label)", "old"},
		{`stats pct(n, 75)`, "pct(n, 75)", "3"},
		{`stats stddev(n)`, "stddev(n)", "1.7320508075688772"},
		{`sort @timestamp desc | stats earliest(label)`, "earliest(label)", "old"},
		{`sort @timestamp asc | stats latest(label)`, "latest(label)", "new"},
		{`stats count(*) by bin(300s) | display bin(300s)`, "bin(300s)", "1970-01-01 00:00:00.000"},
		{`stats count(*) by bin(1m) as bucket | display bucket`, "bucket", "1970-01-01 00:00:00.000"},
		{`stats count(*) by bin(1h) | display bin(1h)`, "bin(1h)", "1970-01-01 00:00:00.000"},
		{`stats count(*) by bin(1d) | display bin(1d)`, "bin(1d)", "1970-01-01 00:00:00.000"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			q, err := ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			input := records
			if strings.HasPrefix(tc.query, "fields") {
				input = records[:1]
			}
			rows := q.Run(input)
			want := ResultField{tc.field, tc.value}
			if len(rows) == 1 && len(rows[0]) > 0 && rows[0][0].Field == want.Field {
				if rows[0][0] == want {
					return
				}
				if tc.field == "stddev(n)" {
					got, valid := number(rows[0][0].Value)
					expected, _ := number(want.Value)
					if valid && math.Abs(got-expected) < 1e-12 {
						return
					}
				}
			}
			{
				t.Errorf("rows = %v, want one row starting with %v", rows, want)
			}
		})
	}
}

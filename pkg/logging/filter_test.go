package logging

import (
	"encoding/json"
	"testing"
)

const sampleEntry = `{
	"logName": "projects/my-project/logs/run.googleapis.com%2Fstdout",
	"resource": {"type": "cloud_run_revision", "labels": {"service_name": "web", "location": "europe-west1"}},
	"severity": "ERROR",
	"timestamp": "2026-12-03T12:00:00.5Z",
	"textPayload": "Payment FAILED for order 42",
	"labels": {"run.googleapis.com/task_index": "3", "env": "dev"},
	"httpRequest": {"status": 503, "responseSize": "2048", "requestMethod": "POST"},
	"jsonPayload": {"tags": ["a", "b"], "user": {"id": "u-1"}}
}`

func TestFilter(t *testing.T) {
	var e map[string]any
	if err := json.Unmarshal([]byte(sampleEntry), &e); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		q    string
		want bool
	}{
		{"", true},
		{`resource.type="cloud_run_revision"`, true},
		{`resource.type=CLOUD_RUN_REVISION`, true}, // ignores case
		{`resource.type="cloud_run_job"`, false},
		{`resource.labels.service_name=web AND severity>=WARNING`, true},
		{`resource.labels.service_name=web severity>=WARNING`, true}, // AND by adjacency
		{`severity>=CRITICAL`, false},
		{`severity<500`, false},
		{`severity=(INFO OR ERROR)`, true},
		{`severity=(INFO OR WARNING)`, false},
		{`severity!=ERROR`, false},
		{`NOT severity=ERROR`, false},
		{`-severity=ERROR`, false},
		{`-(severity=INFO OR resource.type=gce_instance)`, true},
		{`severity=INFO OR textPayload:"failed"`, true}, // : is a case-insensitive substring
		{`textPayload:"refunded"`, false},
		{`textPayload=~"FAILED for order \\d+"`, true},
		{`textPayload=~"failed"`, false}, // regular expressions keep case
		{`textPayload!~"failed"`, true},
		{`timestamp>="2026-12-03T12:00:00Z"`, true},
		{`timestamp<"2026-12-03T12:00:00Z"`, false},
		{`timestamp>="2026-12-04"`, false},
		{`labels."run.googleapis.com/task_index"="3"`, true},
		{`labels.env:*`, true},
		{`labels.region:*`, false},
		{`http_request.status>=500`, true}, // snake_case field names
		{`httpRequest.responseSize>1000`, true},
		{`httpRequest.status=50`, false},
		{`jsonPayload.tags=b`, true}, // any element of a list
		{`jsonPayload.user.id="u-1"`, true},
		{`jsonPayload:"u-1"`, true},
		{`log_id("run.googleapis.com/stdout")`, true},
		{`log_id("run.googleapis.com/stderr")`, false},
		{`"order 42"`, true}, // anywhere
		{`SEARCH("payment")`, true},
		{`source("projects/my-project")`, true},
		{`source("projects/my-project-two")`, false},
		{`source("projects/my-proj")`, false},
		{`labels.env=(dev AND prod)`, false},
		{`labels.env=(dev OR prod)`, true},
		// Cloud Monitoring's value functions, which keep case.
		{`resource.type = starts_with("cloud_run")`, true},
		{`resource.type = starts_with("CLOUD_RUN")`, false},
		{`resource.type = ends_with("_revision")`, true},
		{`resource.type != ends_with("_revision")`, false},
		{`textPayload = has_substring("FAILED")`, true},
		{`labels.env = one_of("prod", "dev")`, true},
		{`labels.env = one_of("prod","staging")`, false},
		{`resource.labels.service_name = monitoring.regex.full_match("w.b")`, true},
		{`resource.labels.service_name = monitoring.regex.full_match("w")`, false},
		{`nowhere`, false},
		{`(severity=ERROR OR severity=INFO) AND resource.labels.location="europe-west1"`, true},
	} {
		f, err := parseFilter(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := f == nil || f.match(e); got != c.want {
			t.Errorf("%s: %v, want %v", c.q, got, c.want)
		}
	}
	for _, bad := range []string{`resource.type = starts_with()`, `resource.type = starts_with("a", "b")`, `resource.type > starts_with("a")`,
		`resource.type = lowercase("a")`, `resource.type = starts_with("a"`, `severity=`, `(severity=ERROR`, `textPayload="open`, `textPayload=~"("`, `severity=ERROR)`, `unknown_fn("x")`, `severity=(ERROR OR`} {
		if _, err := parseFilter(bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

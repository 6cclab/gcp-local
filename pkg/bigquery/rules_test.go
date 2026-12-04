package bigquery

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestParseRoute(t *testing.T) {
	for _, c := range []struct {
		path string
		want route
		ok   bool
	}{
		{"/projects", route{kind: kindProjects}, true},
		{"/projects/p/serviceAccount", route{kind: kindServiceAccount, project: "p"}, true},
		{"/projects/p/datasets", route{kind: kindDatasets, project: "p"}, true},
		{"/projects/p/datasets/d", route{kind: kindDataset, project: "p", dataset: "d"}, true},
		{"/projects/p/datasets/d/tables", route{kind: kindTables, project: "p", dataset: "d"}, true},
		{"/projects/p/datasets/d/tables/t", route{kind: kindTable, project: "p", dataset: "d", table: "t"}, true},
		{"/projects/p/datasets/d/tables/t:setIamPolicy", route{kind: kindIAM, project: "p", dataset: "d", table: "t", verb: "setIamPolicy", resource: "projects/p/datasets/d/tables/t"}, true},
		{"/projects/p/datasets/d/routines/r:getIamPolicy", route{kind: kindIAM, project: "p", dataset: "d", table: "r", verb: "getIamPolicy", resource: "projects/p/datasets/d/routines/r"}, true},
		// Not an IAM method: a table name (table ids have no colons), which the emulator won't find.
		{"/projects/p/datasets/d/tables/t:other", route{kind: kindTable, project: "p", dataset: "d", table: "t:other"}, true},
		{"/projects/p/datasets/d/tables/t/insertAll", route{kind: kindOther, project: "p", dataset: "d", table: "t"}, true},
		{"/projects/p/datasets/d/tables/t/data", route{kind: kindOther, project: "p", dataset: "d", table: "t"}, true},
		{"/projects/p/queries", route{kind: kindOther, project: "p"}, true},
		{"/projects/p/jobs/j", route{kind: kindOther, project: "p"}, true},
		{"/other", route{}, false},
	} {
		got, ok := parseRoute(c.path)
		if ok != c.ok || got != c.want {
			t.Errorf("parseRoute(%q) = %+v, %v; want %+v, %v", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestInt64Strings(t *testing.T) {
	in := `{"defaultTableExpirationMs":3600000,"labels":{"a":"b"},"timePartitioning":{"expirationMs":86400000,"type":"DAY"},
		"schema":{"fields":[{"name":"n","type":"NUMERIC","precision":10,"scale":2}]},
		"externalDataConfiguration":{"maxBadRecords":5},"big":12345678901234567890,"flag":true}`
	var got, want map[string]any
	if err := json.Unmarshal(int64Strings([]byte(in)), &got); err != nil {
		t.Fatal(err)
	}
	json.Unmarshal([]byte(`{"defaultTableExpirationMs":"3600000","labels":{"a":"b"},"timePartitioning":{"expirationMs":"86400000","type":"DAY"},
		"schema":{"fields":[{"name":"n","type":"NUMERIC","precision":"10","scale":"2"}]},
		"externalDataConfiguration":{"maxBadRecords":5},"big":"12345678901234567890","flag":true}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	// Not an object: left for the emulator to reject.
	if got := string(int64Strings([]byte("nonsense"))); got != "nonsense" {
		t.Errorf("non-JSON body changed: %s", got)
	}
}

func TestFillDataset(t *testing.T) {
	ds := map[string]any{"datasetReference": map[string]any{"projectId": "p", "datasetId": "d"}, "id": "d", "labels": map[string]any{"a": "b"}}
	meta := datasetMeta{Access: defaultAccess(), Created: 1000, Modified: 2000}
	fillDataset(ds, "p", "d", meta, "http://localhost:9022")
	for k, want := range map[string]any{
		"kind": "bigquery#dataset", "id": "p:d", "selfLink": "http://localhost:9022/bigquery/v2/projects/p/datasets/d",
		"creationTime": "1000", "lastModifiedTime": "2000", "location": "US",
	} {
		if ds[k] != want {
			t.Errorf("%s = %v, want %v", k, ds[k], want)
		}
	}
	b, _ := json.Marshal(ds["access"])
	if string(b) != string(defaultAccess()) {
		t.Errorf("access = %s", b)
	}
	etag := ds["etag"]
	if etag == "" || etag == nil {
		t.Fatal("no etag")
	}
	// The etag follows the dataset's fields.
	fillDataset(ds, "p", "d", meta, "http://localhost:9022")
	if ds["etag"] != etag {
		t.Errorf("etag changed with nothing else: %v, %v", etag, ds["etag"])
	}
	ds["description"] = "changed"
	fillDataset(ds, "p", "d", meta, "http://localhost:9022")
	if ds["etag"] == etag {
		t.Error("etag didn't change with the description")
	}
	// A location the emulator has is kept.
	eu := map[string]any{"location": "EU"}
	fillDataset(eu, "p", "d", meta, "")
	if eu["location"] != "EU" {
		t.Errorf("location = %v", eu["location"])
	}
}

func TestFillListedDataset(t *testing.T) {
	ds := map[string]any{"datasetReference": map[string]any{"projectId": "p", "datasetId": "d"}, "id": "d"}
	fillListedDataset(ds, "p")
	if ds["id"] != "p:d" || ds["kind"] != "bigquery#dataset" || ds["location"] != "US" {
		t.Errorf("got %v", ds)
	}
}

func TestRewriteLinks(t *testing.T) {
	in := `{"selfLink":"http://0.0.0.0:9050/bigquery/v2/projects/p/datasets/d/tables/t"}`
	want := `{"selfLink":"http://localhost:9022/bigquery/v2/projects/p/datasets/d/tables/t"}`
	if got := string(rewriteLinks([]byte(in), "http://localhost:9022")); got != want {
		t.Errorf("got %s", got)
	}
}

func TestJobDefaults(t *testing.T) {
	id := func() string { return "job_new" }
	var got map[string]any
	json.Unmarshal(jobDefaults([]byte(`{"configuration":{"load":{"sourceUris":["gs://b/o.csv"]}}}`), id), &got)
	if f := got["configuration"].(map[string]any)["load"].(map[string]any)["sourceFormat"]; f != "CSV" {
		t.Errorf("sourceFormat = %v, want CSV", f)
	}
	if j := got["jobReference"].(map[string]any)["jobId"]; j != "job_new" {
		t.Errorf("jobId = %v", j)
	}
	for _, in := range []string{
		`{"configuration":{"load":{"sourceFormat":"NEWLINE_DELIMITED_JSON"}},"jobReference":{"jobId":"mine"}}`, // kept
		`{"configuration":{"query":{"query":"SELECT 1"}},"jobReference":{"jobId":"mine"}}`,
		`not json`,
	} {
		out := jobDefaults([]byte(in), id)
		var a, b any
		json.Unmarshal([]byte(in), &a)
		json.Unmarshal(out, &b)
		if toJSON(a) != toJSON(b) {
			t.Errorf("jobDefaults(%s) = %s", in, out)
		}
	}
}

func TestCSVForEmulator(t *testing.T) {
	for _, c := range []struct {
		in, delim, want string
		skip            int
	}{
		{"1,a\n2,b\n", "", "id,c\n1,a\n2,b\n", 0},
		{"id,c\n1,a\n", "", "id,c\n1,a\n", 1},
		{"x\ny\n1,a", "", "id,c\n1,a", 2},
		{"only a header", "", "id,c\n", 1},
		{"1|a\n", "|", "id|c\n1|a\n", 0},
	} {
		if got := string(csvForEmulator([]byte(c.in), c.skip, []string{"id", "c"}, c.delim)); got != c.want {
			t.Errorf("csvForEmulator(%q, skip %d) = %q, want %q", c.in, c.skip, got, c.want)
		}
	}
}

func TestMsTimes(t *testing.T) {
	m := map[string]any{"creationTime": "1796397259", "endTime": "1796397259123", "startTime": "", "other": "5"}
	msTimes(m, "creationTime", "endTime", "startTime")
	if m["creationTime"] != "1796397259000" || m["endTime"] != "1796397259123" || m["startTime"] != "" || m["other"] != "5" {
		t.Errorf("got %v", m)
	}
}

func TestRowsInSchemaCase(t *testing.T) {
	schema := []field{{Name: "id"}, {Name: "customer"}, {Name: "address", Fields: []field{{Name: "city"}}}, {Name: "Items", Fields: []field{{Name: "sku"}}}}
	in := `{"skipInvalidRows":true,"rows":[{"insertId":"a","json":{"ID":12345678901234567890,"Customer":"ana","ADDRESS":{"City":"Porto"},"items":[{"SKU":"x"}],"extra":1}}]}`
	want := `{"rows":[{"insertId":"a","json":{"Items":[{"sku":"x"}],"address":{"city":"Porto"},"customer":"ana","extra":1,"id":12345678901234567890}}],"skipInvalidRows":true}`
	if got := string(rowsInSchemaCase([]byte(in), schema)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// An exact match wins over one in another case.
	both := []field{{Name: "Name"}, {Name: "name"}}
	if got := string(rowsInSchemaCase([]byte(`{"rows":[{"json":{"name":1}}]}`), both)); got != `{"rows":[{"json":{"name":1}}]}` {
		t.Errorf("exact match: %s", got)
	}
	if got := string(rowsInSchemaCase([]byte("nonsense"), schema)); got != "nonsense" {
		t.Errorf("non-JSON body changed: %s", got)
	}
}

func TestParamStrings(t *testing.T) {
	in := `{"query":"SELECT @a","queryParameters":[{"name":"a","parameterType":{"type":"INT64"},"parameterValue":{"value":35}},
		{"name":"b","parameterValue":{"value":true}},{"name":"c","parameterValue":{"arrayValues":[{"value":1.5},{"value":"x"}]}},
		{"name":"d","parameterValue":{"structValues":{"f":{"value":12345678901234567890}}}}],"maxResults":10}`
	var got, want any
	json.Unmarshal(paramStrings([]byte(in)), &got)
	json.Unmarshal([]byte(`{"query":"SELECT @a","queryParameters":[{"name":"a","parameterType":{"type":"INT64"},"parameterValue":{"value":"35"}},
		{"name":"b","parameterValue":{"value":"true"}},{"name":"c","parameterValue":{"arrayValues":[{"value":"1.5"},{"value":"x"}]}},
		{"name":"d","parameterValue":{"structValues":{"f":{"value":"12345678901234567890"}}}}],"maxResults":10}`), &want)
	if toJSON(got) != toJSON(want) {
		t.Errorf("got  %s\nwant %s", toJSON(got), toJSON(want))
	}
	// Numbers outside the parameters stay numbers; a job's parameters are found too.
	job := `{"configuration":{"query":{"query":"x","queryParameters":[{"parameterValue":{"value":2}}]}},"value":3}`
	if got := string(paramStrings([]byte(job))); got != `{"configuration":{"query":{"query":"x","queryParameters":[{"parameterValue":{"value":"2"}}]}},"value":3}` {
		t.Errorf("job: %s", got)
	}
}

func TestParseContentRange(t *testing.T) {
	for _, c := range []struct {
		in           string
		first, total int64
		ok           bool
	}{
		{"bytes 0-9/10", 0, 10, true},
		{"bytes 10-19/*", 10, -1, true},
		{"bytes */20", -1, 20, true},
		{"bytes 0-9", 0, 0, false},
		{"", 0, 0, false},
	} {
		first, total, ok := parseContentRange(c.in)
		if first != c.first || total != c.total || ok != c.ok {
			t.Errorf("parseContentRange(%q) = %d, %d, %v", c.in, first, total, ok)
		}
	}
}

func TestInferAndMergeColumns(t *testing.T) {
	c, ok := inferColumn("p", map[string]any{"s": "x", "n": 1.5, "b": true, "l": []any{map[string]any{"a": "1"}, map[string]any{"b": 2.0}}}, false)
	got, _ := json.Marshal(c)
	if !ok || string(got) != `{"name":"p","type":"RECORD","fields":[{"name":"b","type":"BOOLEAN"},{"name":"l","type":"RECORD","mode":"REPEATED","fields":[{"name":"a","type":"STRING"},{"name":"b","type":"FLOAT"}]},{"name":"n","type":"FLOAT"},{"name":"s","type":"STRING"}]}` {
		t.Errorf("inferColumn: %s", got)
	}
	if c, _ := inferColumn("t", "2026-12-04T09:00:00Z", true); c.Type != "TIMESTAMP" {
		t.Errorf("a time column is %s", c.Type)
	}
	for _, v := range []any{[]any{[]any{"a"}}, []any{"a", 1.0}} {
		if _, ok := inferColumn("x", v, false); ok {
			t.Errorf("%v has a column", v)
		}
	}
	if v, ok := cleanValue(map[string]any{"a": nil, "b": map[string]any{}, "c": []any{nil}, "d": []any{nil, "x"}}); !ok || fmt.Sprint(v) != "map[d:[x]]" {
		t.Errorf("cleanValue: %v", v)
	}

	have := []column{{Name: "msg", Type: "STRING"}, {Name: "rec", Type: "STRUCT", Fields: []column{{Name: "a", Type: "INT64"}}}}
	out, changed, err := mergeColumns(have, []column{{Name: "MSG", Type: "STRING"}, {Name: "rec", Type: "RECORD", Fields: []column{{Name: "b", Type: "FLOAT"}}}})
	if err != nil || !changed || len(out) != 2 || len(out[1].Fields) != 2 || len(have[1].Fields) != 1 {
		t.Errorf("merge: %v %v %v; have %v", out, changed, err, have)
	}
	if _, changed, err := mergeColumns(have, []column{{Name: "msg", Type: "STRING"}}); changed || err != nil {
		t.Errorf("merging what's there: %v %v", changed, err)
	}
	for _, add := range []column{{Name: "msg", Type: "FLOAT"}, {Name: "msg", Type: "STRING", Mode: "REPEATED"}, {Name: "rec", Type: "RECORD", Fields: []column{{Name: "a", Type: "STRING"}}}} {
		if _, _, err := mergeColumns(have, []column{add}); err == nil {
			t.Errorf("%v merged", add)
		}
	}
}

func TestDecodeRow(t *testing.T) {
	cols := []column{{Name: "t", Type: "TIMESTAMP"}, {Name: "tags", Type: "STRING", Mode: "REPEATED"}, {Name: "p", Type: "RECORD", Fields: []column{{Name: "m", Type: "STRING"}, {Name: "n", Type: "FLOAT"}}}, {Name: "gone", Type: "STRING"}}
	var f []cell
	json.Unmarshal([]byte(`[{"v":"1796374800.123"},{"v":[{"v":"a"},{"v":"b"}]},{"v":{"f":[{"v":"hi"},{"v":null}]}},{"v":null}]`), &f)
	got, _ := json.Marshal(decodeRow(cols, f))
	if string(got) != `{"p":{"m":"hi"},"t":"1796374800.123","tags":["a","b"]}` {
		t.Errorf("decodeRow: %s", got)
	}
}

package sfn

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decode(t *testing.T, raw string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestParseCSV(t *testing.T) {
	for name, tc := range map[string]struct {
		body, delimiter, location string
		headers                   []string
		want                      string
	}{
		"first row header":    {body: "id,name\n1,ada\n2,grace\n", location: "FIRST_ROW", want: `[{"id":"1","name":"ada"},{"id":"2","name":"grace"}]`},
		"given header":        {body: "1,ada\n2,grace\n", location: "GIVEN", headers: []string{"id", "name"}, want: `[{"id":"1","name":"ada"},{"id":"2","name":"grace"}]`},
		"quoted comma":        {body: "id,name\n1,\"ada, countess\"\n", location: "FIRST_ROW", want: `[{"id":"1","name":"ada, countess"}]`},
		"doubled quote":       {body: "id,name\n1,\"say \"\"hi\"\"\"\n", location: "FIRST_ROW", want: `[{"id":"1","name":"say \"hi\""}]`},
		"short row":           {body: "a,b,c\n1,2\n", location: "FIRST_ROW", want: `[{"a":"1","b":"2","c":""}]`},
		"long row":            {body: "a,b\n1,2,3\n", location: "FIRST_ROW", want: `[{"a":"1","b":"2"}]`},
		"pipe":                {body: "a|b\n1|2\n", delimiter: "PIPE", location: "FIRST_ROW", want: `[{"a":"1","b":"2"}]`},
		"tab":                 {body: "a\tb\n1\t2\n", delimiter: "TAB", location: "FIRST_ROW", want: `[{"a":"1","b":"2"}]`},
		"blank lines skipped": {body: "a\n1\n\n2\n", location: "FIRST_ROW", want: `[{"a":"1"},{"a":"2"}]`},
		"header only":         {body: "a,b\n", location: "FIRST_ROW", want: `[]`},
		"empty file":          {body: "", location: "FIRST_ROW", want: `[]`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseCSV([]byte(tc.body), tc.delimiter, tc.location, tc.headers)
			if err != nil || !reflect.DeepEqual(any(got), decode(t, tc.want)) {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
	if _, err := parseCSV([]byte("1,2\n"), "", "GIVEN", nil); err == nil {
		t.Fatal("a GIVEN header needs headers")
	}
}

func TestParseJSONL(t *testing.T) {
	got, err := parseJSONL([]byte("{\"a\":1}\n\n 2 \n[3]\n"))
	if want := decode(t, `[{"a":1},2,[3]]`); err != nil || !reflect.DeepEqual(any(got), want) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := parseJSONL([]byte("{\"a\":1}\nnot json\n")); err == nil || !strings.Contains(err.Error(), "Line 2") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseJSONItems(t *testing.T) {
	body := []byte(`{"data":{"items":[{"id":1},{"id":2}],"by~key":{"b":2,"a":1}},"list":[[7,8]]}`)
	for pointer, want := range map[string]string{
		"/data/items":   `[{"id":1},{"id":2}]`,
		"/data/by~0key": `[{"Key":"a","Value":1},{"Key":"b","Value":2}]`,
		"/list/0":       `[7,8]`,
	} {
		got, err := parseJSONItems(body, pointer)
		if err != nil || !reflect.DeepEqual(any(got), decode(t, want)) {
			t.Errorf("%s = %v, %v", pointer, got, err)
		}
	}
	if got, err := parseJSONItems([]byte(`[1,2]`), ""); err != nil || len(got) != 2 {
		t.Errorf("array = %v, %v", got, err)
	}
	for _, pointer := range []string{"/missing", "/list/9", "/data/items/0/id"} {
		if _, err := parseJSONItems(body, pointer); err == nil {
			t.Errorf("%s should not match", pointer)
		}
	}
	if _, err := parseJSONItems([]byte(`3`), ""); err == nil {
		t.Error("a scalar has no items")
	}
}

func TestDecompress(t *testing.T) {
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	writer.Write([]byte("hello"))
	writer.Close()
	for _, key := range []string{"a.csv.gz", "a.csv"} {
		got, err := decompress(key, packed.Bytes())
		if err != nil || string(got) != "hello" {
			t.Errorf("%s = %q, %v", key, got, err)
		}
	}
	if got, _ := decompress("a.csv", []byte("plain")); string(got) != "plain" {
		t.Errorf("plain = %q", got)
	}
	if _, err := decompress("a.gz", []byte("not gzip")); err == nil {
		t.Error("a .gz key that is not gzip should fail")
	}
}

func TestParseInventoryManifest(t *testing.T) {
	manifest, err := parseInventoryManifest([]byte(`{"destinationBucket":"arn:aws:s3:::inventory","fileSchema":"Bucket, Key, Size, LastModifiedDate","files":[{"key":"data/1.csv.gz"},{"key":"data/2.csv.gz"}]}`))
	if err != nil || manifest.Bucket != "inventory" || !reflect.DeepEqual(manifest.Schema, []string{"Bucket", "Key", "Size", "LastModifiedDate"}) || len(manifest.Files) != 2 {
		t.Fatalf("manifest = %+v, %v", manifest, err)
	}
	if _, err := parseInventoryManifest([]byte(`{"files":[]}`)); err == nil {
		t.Fatal("a manifest needs a schema and bucket")
	}
}

func TestBatchItems(t *testing.T) {
	numbers := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = float64(i)
		}
		return out
	}
	sizes := func(batches []any) []int {
		var out []int
		for _, batch := range batches {
			out = append(out, len(batch.(map[string]any)["Items"].([]any)))
		}
		return out
	}
	batches, err := batchItems(numbers(5), 2, 0, nil)
	if err != nil || !reflect.DeepEqual(sizes(batches), []int{2, 2, 1}) {
		t.Fatalf("by count = %v, %v", sizes(batches), err)
	}
	if _, has := batches[0].(map[string]any)["BatchInput"]; has {
		t.Error("no BatchInput was given")
	}
	batches, _ = batchItems(numbers(3), 0, 0, map[string]any{"tag": "x"})
	if !reflect.DeepEqual(sizes(batches), []int{3}) || !reflect.DeepEqual(batches[0].(map[string]any)["BatchInput"], map[string]any{"tag": "x"}) {
		t.Fatalf("one batch = %v", batches)
	}

	// {"Items":[]} is 12 bytes and each item is 7 ("aaaaa" with quotes), so two
	// items and their comma take 27 bytes.
	items := []any{"aaaaa", "bbbbb", "ccccc", "ddddd"}
	batches, err = batchItems(items, 0, 27, nil)
	if err != nil || !reflect.DeepEqual(sizes(batches), []int{2, 2}) {
		t.Fatalf("by bytes = %v, %v", sizes(batches), err)
	}
	for _, batch := range batches {
		if raw, _ := json.Marshal(batch); len(raw) > 27 {
			t.Errorf("batch %s is %d bytes", raw, len(raw))
		}
	}
	// Both limits apply: whichever is reached first closes the batch.
	batches, _ = batchItems(items, 3, 27, nil)
	if !reflect.DeepEqual(sizes(batches), []int{2, 2}) {
		t.Fatalf("count and bytes = %v", sizes(batches))
	}
	batches, _ = batchItems(items, 1, 1000, nil)
	if !reflect.DeepEqual(sizes(batches), []int{1, 1, 1, 1}) {
		t.Fatalf("count first = %v", sizes(batches))
	}
	if _, err = batchItems([]any{"far too long for the limit"}, 0, 20, nil); err == nil {
		t.Fatal("an item that cannot fit in any batch should fail")
	}
	if batches, _ = batchItems(nil, 2, 0, nil); len(batches) != 0 {
		t.Fatalf("no items = %v", batches)
	}
}

func TestTransformResults(t *testing.T) {
	succeeded := map[string]any{"executionArn": "arn:1", "name": "1", "status": "SUCCEEDED", "input": `1`, "output": `[1,2]`, "startDate": 1.0, "stopDate": 2.0, "stateMachineArn": "sm"}
	plain := map[string]any{"executionArn": "arn:2", "name": "2", "status": "SUCCEEDED", "input": `2`, "output": `3`, "startDate": 1.0, "stopDate": 2.0, "stateMachineArn": "sm"}
	failed := map[string]any{"executionArn": "arn:3", "name": "3", "status": "FAILED", "input": `3`, "error": "Oops", "cause": "bad", "startDate": 1.0, "stopDate": 2.0, "stateMachineArn": "sm"}
	children := []document{succeeded, plain, failed}

	compact := transformResults("COMPACT", children)
	if !reflect.DeepEqual(compact[:2], []any{[]any{1.0, 2.0}, 3.0}) || compact[2].(document)["Status"] != "FAILED" {
		t.Fatalf("compact = %v", compact)
	}
	flat := transformResults("FLATTEN", children)
	if !reflect.DeepEqual(flat[:3], []any{1.0, 2.0, 3.0}) || len(flat) != 4 {
		t.Fatalf("flatten = %v", flat)
	}
	none := transformResults("NONE", children)
	entry := none[0].(document)
	if entry["ExecutionArn"] != "arn:1" || entry["Output"] != `[1,2]` || entry["StartDate"] != "1970-01-01T00:00:01.000Z" || entry["RedriveStatus"] != "NOT_REDRIVABLE" {
		t.Fatalf("entry = %v", entry)
	}
	if bad := none[2].(document); bad["Error"] != "Oops" || bad["Cause"] != "bad" || bad["RedriveStatus"] != "REDRIVABLE" {
		t.Fatalf("failed entry = %v", bad)
	}
}

func TestEncodeResults(t *testing.T) {
	values := []any{map[string]any{"a": 1}, 2.0}
	if got := string(encodeResults(values, "JSON")); got != `[{"a":1},2]` {
		t.Errorf("JSON = %s", got)
	}
	if got := string(encodeResults(values, "JSONL")); got != "{\"a\":1}\n2\n" {
		t.Errorf("JSONL = %q", got)
	}
}

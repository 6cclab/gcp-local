package firehose

import (
	"reflect"
	"testing"
)

func TestExtractPartitionKeys(t *testing.T) {
	tests := []struct {
		name, query, data string
		want              map[string]string
		fail              bool
	}{
		{"string and number", `{customer: .customer_id, shard: .meta.shard}`, `{"customer_id":"c-7","meta":{"shard":3}}`, map[string]string{"customer": "c-7", "shard": "3"}, false},
		{"boolean", `{ok: .ok}`, `{"ok":true}`, map[string]string{"ok": "true"}, false},
		{"computed", `{day: (.at | .[0:10])}`, `{"at":"2026-12-05T10:00:00Z"}`, map[string]string{"day": "2026-12-05"}, false},
		{"missing field is null", `{customer: .customer_id}`, `{"other":1}`, nil, true},
		{"nested value", `{customer: .meta}`, `{"meta":{"a":1}}`, nil, true},
		{"not an object", `.customer_id`, `{"customer_id":"c-7"}`, nil, true},
		{"bad query", `{customer: `, `{}`, nil, true},
		{"bad record", `{a: .a}`, `not json`, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractPartitionKeys(tc.query, []byte(tc.data))
			if (err != nil) != tc.fail || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, %v; want %v, fail=%v", got, err, tc.want, tc.fail)
			}
		})
	}
}

func TestExpandPartitionKeys(t *testing.T) {
	keys := map[string]string{
		PartitionKeyName(queryKeyNamespace, "customer"): "c-7",
		PartitionKeyName(lambdaKeyNamespace, "region"):  "eu",
	}
	got, err := ExpandPartitionKeys("data/!{partitionKeyFromQuery:customer}/!{partitionKeyFromLambda:region}/!{timestamp:yyyy}/", keys)
	if err != nil || got != "data/c-7/eu/!{timestamp:yyyy}/" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := ExpandPartitionKeys("data/!{partitionKeyFromQuery:missing}/", keys); err == nil {
		t.Error("a prefix with an unknown key expanded")
	}
	// The same name in the other namespace is a different key.
	if _, err := ExpandPartitionKeys("!{partitionKeyFromLambda:customer}/", keys); err == nil {
		t.Error("a Lambda key was read from the query namespace")
	}
}

func TestDeaggregate(t *testing.T) {
	got, err := Deaggregate("JSON", "", []byte(`{"a":1}{"a":2} {"a":3}`))
	if err != nil || len(got) != 3 || string(got[2]) != `{"a":3}` {
		t.Errorf("JSON: %q, %v", got, err)
	}
	got, err = Deaggregate("DELIMITED", "|", []byte("a|b||c|"))
	if err != nil || len(got) != 3 || string(got[2]) != "c" {
		t.Errorf("delimited: %q, %v", got, err)
	}
	if _, err := Deaggregate("JSON", "", []byte(`{"a":`)); err == nil {
		t.Error("truncated JSON deaggregated")
	}
	if _, err := Deaggregate("DELIMITED", "", []byte("a")); err == nil {
		t.Error("a delimited record without a delimiter deaggregated")
	}
}

func TestInferSchema(t *testing.T) {
	rows, err := parseJSONRecords([]byte(`{"id":1,"price":1.5,"ok":true,"name":"a","tags":["x"]}
{"id":2,"price":2,"ok":false,"name":"b","extra":null}`))
	if err != nil {
		t.Fatal(err)
	}
	got := InferSchema(rows)
	want := []Column{{"id", colInt}, {"name", colString}, {"ok", colBool}, {"price", colDouble}, {"tags", colString}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("schema = %v, want %v", got, want)
	}
	if _, err := parseJSONRecords([]byte(`[1,2]`)); err == nil {
		t.Error("a JSON array parsed as a record")
	}
}

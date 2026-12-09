package pubsub

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/hamba/avro/v2"
	"github.com/hamba/avro/v2/ocf"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

var t0 = time.Date(2026, 12, 3, 4, 10, 0, 0, time.UTC)

func TestDatetimeFormats(t *testing.T) {
	for _, tc := range []struct {
		format, want string
		ok           bool
	}{
		{"", "2026-12-03T04:10:00+00:00", true},
		{"YYYY-MM-DD/hh:mm:ss", "2026-12-03/04:10:00", true},
		{"YYYYMMDDThhmmssZ", "20261203T041000Z", true},
		{"YY-MM-DD hh:mm:ss", "", false},    // a space isn't allowed
		{"YYYY-MM-DD", "", false},           // no time
		{"YYYY-MM-DD-YY hhmmss", "", false}, // year twice, and a space
		{"YYYY-MM-DDThh:mm:ssZZ", "", false},
	} {
		err := checkDatetimeFormat(tc.format)
		if (err == nil) != tc.ok {
			t.Errorf("%q: error %v, want ok=%v", tc.format, err, tc.ok)
			continue
		}
		if tc.ok {
			if got := formatDatetime(tc.format, t0); got != tc.want {
				t.Errorf("%q: got %q, want %q", tc.format, got, tc.want)
			}
		}
	}
}

func TestObjectNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *pubsubpb.CloudStorageConfig
		want string
	}{
		{"bare", &pubsubpb.CloudStorageConfig{}, "2026-12-03T04:10:00+00:00_u1"},
		{"prefix and suffix", &pubsubpb.CloudStorageConfig{FilenamePrefix: "prod_", FilenameSuffix: "_archive"}, "prod_2026-12-03T04:10:00+00:00_u1_archive"},
		{"folder", &pubsubpb.CloudStorageConfig{FilenamePrefix: "logs/", FilenameDatetimeFormat: "YYYY/MM/DD/hh:mm:ss", FilenameSuffix: ".txt"}, "logs/2026/12/03/04:10:00_u1.txt"},
		{"separator ends the format", &pubsubpb.CloudStorageConfig{FilenameDatetimeFormat: "YYYY-MM-DDThh:mm:ss-"}, "2026-12-03T04:10:00-u1"},
	} {
		if got := objectName(tc.cfg, t0.In(time.FixedZone("x", 3600)), "u1"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestValidateExport(t *testing.T) {
	bqOK := func() *pubsubpb.BigQueryConfig { return &pubsubpb.BigQueryConfig{Table: "p.d.t"} }
	gcsOK := func() *pubsubpb.CloudStorageConfig { return &pubsubpb.CloudStorageConfig{Bucket: "b"} }
	for _, tc := range []struct {
		name string
		sub  *pubsubpb.Subscription
		want string // a part of the message; "" is valid
	}{
		{"bigquery", &pubsubpb.Subscription{BigqueryConfig: bqOK()}, ""},
		{"gcs", &pubsubpb.Subscription{CloudStorageConfig: gcsOK()}, ""},
		{"two destinations", &pubsubpb.Subscription{BigqueryConfig: bqOK(), CloudStorageConfig: gcsOK()}, "only one of"},
		{"push too", &pubsubpb.Subscription{BigqueryConfig: bqOK(), PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://x"}}, "only one of"},
		{"table form", &pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "d.t"}}, "project.dataset.table"},
		{"both schemas", &pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", UseTopicSchema: true, UseTableSchema: true}}, "not both"},
		{"drop without schema", &pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", DropUnknownFields: true}}, "drop_unknown_fields"},
		{"exactly once", &pubsubpb.Subscription{BigqueryConfig: bqOK(), EnableExactlyOnceDelivery: true}, "Exactly-once"},
		{"no bucket", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{}}, "bucket"},
		{"gs:// bucket", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "gs://b"}}, "without gs://"},
		{"suffix slash", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "b", FilenameSuffix: "x/"}}, "slash"},
		{"short duration", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "b", MaxDuration: durationpb.New(30 * time.Second)}}, "1 and 10 minutes"},
		{"long duration", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "b", MaxDuration: durationpb.New(11 * time.Minute)}}, "1 and 10 minutes"},
		{"small bytes", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "b", MaxBytes: 10}}, "max_bytes"},
		{"few messages", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "b", MaxMessages: 10}}, "max_messages"},
		{"bad format", &pubsubpb.Subscription{CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "b", FilenameDatetimeFormat: "YYYY"}}, "filename_datetime_format"},
	} {
		err := validateExport(tc.sub)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil || status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want InvalidArgument containing %q", tc.name, err, tc.want)
		}
	}
}

func TestTextFileIsOneLinePerMessage(t *testing.T) {
	got := textFile([]*pubsubpb.PubsubMessage{{Data: []byte("a")}, {Data: []byte("b c")}})
	if string(got) != "a\nb c\n" {
		t.Fatalf("got %q", got)
	}
}

func readAvro(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	dec, err := ocf.NewDecoder(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for dec.HasNext() {
		var v map[string]any
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func TestAvroFiles(t *testing.T) {
	msgs := []*pubsubpb.PubsubMessage{
		{Data: []byte("one"), MessageId: "7", PublishTime: timestamppb.New(t0), Attributes: map[string]string{"k": "v"}, OrderingKey: "o"},
	}
	plain := readAvro(t, mustAvro(t, "projects/p/subscriptions/s", &pubsubpb.CloudStorageConfig_AvroConfig{}, msgs))
	if len(plain) != 1 || string(plain[0]["data"].([]byte)) != "one" || len(plain[0]) != 1 {
		t.Fatalf("plain: %v", plain)
	}
	meta := readAvro(t, mustAvro(t, "projects/p/subscriptions/s", &pubsubpb.CloudStorageConfig_AvroConfig{WriteMetadata: true}, msgs))
	r := meta[0]
	attrs := r["attributes"].(map[string]any)
	if r["subscription_name"] != "projects/p/subscriptions/s" || r["message_id"] != "7" || !r["publish_time"].(time.Time).Equal(t0) ||
		attrs["k"] != "v" || attrs["ordering_key"] != "o" || string(r["data"].([]byte)) != "one" {
		t.Fatalf("metadata: %v", meta)
	}
}

func mustAvro(t *testing.T, sub string, c *pubsubpb.CloudStorageConfig_AvroConfig, msgs []*pubsubpb.PubsubMessage) []byte {
	t.Helper()
	b, err := avroFile(sub, c, msgs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAvroFileWithTopicSchema(t *testing.T) {
	schema := avro.MustParse(`{"type":"record","name":"R","fields":[{"name":"n","type":"long"},{"name":"s","type":["null","string"]}]}`)
	v := avroValidator{schema}
	msg := &pubsubpb.PubsubMessage{Data: []byte(`{"n": 5, "s": {"string": "hi"}}`)}
	decode := func(m *pubsubpb.PubsubMessage) (any, error) { return v.decode(m.Data, pubsubpb.Encoding_JSON) }
	b, err := avroFile("s", &pubsubpb.CloudStorageConfig_AvroConfig{UseTopicSchema: true}, []*pubsubpb.PubsubMessage{msg}, schema, decode)
	if err != nil {
		t.Fatal(err)
	}
	got := readAvro(t, b)
	if len(got) != 1 || got[0]["n"] != int64(5) || got[0]["s"] != "hi" {
		t.Fatalf("got %v", got)
	}
}

func TestJSONToAvroRejectsWrongTypes(t *testing.T) {
	v := avroValidator{avro.MustParse(`{"type":"record","name":"R","fields":[{"name":"n","type":"long"}]}`)}
	if _, err := v.decode([]byte(`{"n":"five"}`), pubsubpb.Encoding_JSON); err == nil {
		t.Fatal("a string for a long was accepted")
	}
}

var cols = []bigquery.Column{
	{Name: "data", Type: "STRING"}, {Name: "subscription_name", Type: "STRING"}, {Name: "message_id", Type: "STRING"},
	{Name: "publish_time", Type: "TIMESTAMP"}, {Name: "attributes", Type: "JSON"},
}

func msg() *pubsubpb.PubsubMessage {
	return &pubsubpb.PubsubMessage{Data: []byte(`{"a":1}`), MessageId: "9", PublishTime: timestamppb.New(t0), Attributes: map[string]string{"k": "v"}}
}

func TestBigQueryRows(t *testing.T) {
	t.Run("data column", func(t *testing.T) {
		row, err := bqRow(&pubsubpb.BigQueryConfig{Table: "p.d.t"}, "s", cols[:1], msg(), nil)
		if err != nil || len(row) != 1 || row["data"] != `{"a":1}` {
			t.Fatalf("%v %v", row, err)
		}
	})
	t.Run("bytes data column is base64", func(t *testing.T) {
		row, _ := bqRow(&pubsubpb.BigQueryConfig{Table: "p.d.t"}, "s", []bigquery.Column{{Name: "DATA", Type: "BYTES"}}, msg(), nil)
		if row["DATA"] != "eyJhIjoxfQ==" {
			t.Fatalf("%v", row)
		}
	})
	t.Run("metadata", func(t *testing.T) {
		row, err := bqRow(&pubsubpb.BigQueryConfig{Table: "p.d.t", WriteMetadata: true}, "projects/p/subscriptions/s", cols, msg(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var attrs map[string]string
		json.Unmarshal([]byte(row["attributes"].(string)), &attrs)
		if row["subscription_name"] != "projects/p/subscriptions/s" || row["message_id"] != "9" || row["publish_time"] != "2026-12-03T04:10:00Z" || attrs["k"] != "v" {
			t.Fatalf("%v", row)
		}
	})
	t.Run("missing columns are mismatches", func(t *testing.T) {
		for name, c := range map[string]struct {
			cfg  *pubsubpb.BigQueryConfig
			cols []bigquery.Column
		}{
			"no data":          {&pubsubpb.BigQueryConfig{Table: "p.d.t"}, cols[1:]},
			"data is integer":  {&pubsubpb.BigQueryConfig{Table: "p.d.t"}, []bigquery.Column{{Name: "data", Type: "INTEGER"}}},
			"no metadata":      {&pubsubpb.BigQueryConfig{Table: "p.d.t", WriteMetadata: true}, cols[:1]},
			"json column text": {&pubsubpb.BigQueryConfig{Table: "p.d.t"}, []bigquery.Column{{Name: "data", Type: "JSON"}}},
		} {
			m := msg()
			if name == "json column text" {
				m.Data = []byte("not json")
			}
			_, err := bqRow(c.cfg, "s", c.cols, m, nil)
			var mm schemaMismatch
			if !errors.As(err, &mm) {
				t.Errorf("%s: got %v", name, err)
			}
		}
	})
	t.Run("schema fields", func(t *testing.T) {
		tc := []bigquery.Column{{Name: "Name", Type: "STRING"}, {Name: "age", Type: "INTEGER"}}
		fields := map[string]any{"name": "ann", "age": json.Number("3"), "extra": true}
		_, err := bqRow(&pubsubpb.BigQueryConfig{Table: "p.d.t", UseTableSchema: true}, "s", tc, msg(), fields)
		var mm schemaMismatch
		if !errors.As(err, &mm) || !strings.Contains(err.Error(), `"extra"`) {
			t.Fatalf("extra field: %v", err)
		}
		row, err := bqRow(&pubsubpb.BigQueryConfig{Table: "p.d.t", UseTableSchema: true, DropUnknownFields: true}, "s", tc, msg(), fields)
		if err != nil || len(row) != 2 || row["Name"] != "ann" {
			t.Fatalf("dropped: %v %v", row, err)
		}
	})
}

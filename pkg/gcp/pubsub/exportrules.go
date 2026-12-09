package pubsub

// The rules of export subscriptions (BigQuery and Cloud Storage), as pure
// functions: config checks, object names, file contents, table rows.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/hamba/avro/v2"
	"github.com/hamba/avro/v2/ocf"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

const (
	defaultFileDuration = 5 * time.Minute
	minFileDuration     = time.Minute
	maxFileDuration     = 10 * time.Minute
	minFileBytes        = 1000
	maxFileBytes        = 10 << 30
	minFileMessages     = 1000
	defaultDatetime     = "YYYY-MM-DDThh:mm:ss+00:00"
)

func isExport(sub *pubsubpb.Subscription) bool {
	return sub.BigqueryConfig != nil || sub.CloudStorageConfig != nil || sub.BigtableConfig != nil
}

func exportKind(sub *pubsubpb.Subscription) string {
	if sub.BigqueryConfig != nil {
		return "BigQuery"
	}
	if sub.BigtableConfig != nil {
		return "Bigtable"
	}
	return "Cloud Storage"
}

// validateExport checks the delivery settings of a subscription that may
// export. It doesn't look at the topic or at what exists.
func validateExport(sub *pubsubpb.Subscription) error {
	bad := func(format string, a ...any) error { return status.Errorf(codes.InvalidArgument, format, a...) }
	n := 0
	for _, set := range []bool{sub.PushConfig.GetPushEndpoint() != "" || sub.PushConfig.GetNoWrapper() != nil || sub.PushConfig.GetPubsubWrapper() != nil,
		sub.BigqueryConfig != nil, sub.CloudStorageConfig != nil, sub.BigtableConfig != nil} {
		if set {
			n++
		}
	}
	if n > 1 {
		return bad("A subscription can have only one of push_config, bigquery_config, cloud_storage_config and bigtable_config.")
	}
	if c := sub.BigtableConfig; c != nil {
		if !bigtableName.MatchString(c.Table) {
			return bad("bigtable_config.table must be projects/PROJECT/instances/INSTANCE/tables/TABLE.")
		}
		if c.GetMessageMapping() != nil {
			return status.Error(codes.Unimplemented, "gcp-local doesn't emulate Bigtable column family mappings.")
		}
	}
	if sub.EnableExactlyOnceDelivery && isExport(sub) {
		return bad("Exactly-once delivery works with pull subscriptions only. Turn it off to export to %s.", exportKind(sub))
	}
	if c := sub.BigqueryConfig; c != nil {
		if parts := strings.Split(c.Table, "."); len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return bad("bigquery_config.table %q isn't a table. Use project.dataset.table.", c.Table)
		}
		if c.UseTopicSchema && c.UseTableSchema {
			return bad("bigquery_config can use the topic's schema or the table's schema, not both.")
		}
		if c.DropUnknownFields && !c.UseTopicSchema && !c.UseTableSchema {
			return bad("bigquery_config.drop_unknown_fields needs use_topic_schema or use_table_schema.")
		}
	}
	if c := sub.CloudStorageConfig; c != nil {
		if c.Bucket == "" || strings.HasPrefix(c.Bucket, "gs://") {
			return bad("cloud_storage_config.bucket is the bucket's name, without gs://.")
		}
		if strings.HasSuffix(c.FilenameSuffix, "/") {
			return bad("cloud_storage_config.filename_suffix can't end in a slash.")
		}
		if err := checkDatetimeFormat(c.FilenameDatetimeFormat); err != nil {
			return bad("cloud_storage_config.filename_datetime_format: %v", err)
		}
		if c.MaxDuration != nil {
			if d := c.MaxDuration.AsDuration(); d < minFileDuration || d > maxFileDuration {
				return bad("cloud_storage_config.max_duration must be between 1 and 10 minutes.")
			}
		}
		if c.MaxBytes != 0 && (c.MaxBytes < minFileBytes || c.MaxBytes > maxFileBytes) {
			return bad("cloud_storage_config.max_bytes must be between 1 KB and 10 GiB.")
		}
		if c.MaxMessages != 0 && c.MaxMessages < minFileMessages {
			return bad("cloud_storage_config.max_messages must be at least 1000.")
		}
		if c.GetTextConfig() != nil && c.GetAvroConfig() != nil {
			return bad("cloud_storage_config can write text or Avro, not both.")
		}
	}
	return nil
}

// ---- Object names ----

// datetime format tokens, longest first.
var datetimeTokens = []struct{ token, layout string }{
	{"YYYY", "2006"}, {"YY", "06"}, {"MM", "01"}, {"DD", "02"}, {"hh", "15"}, {"mm", "04"}, {"ss", "05"},
}

// checkDatetimeFormat applies Pub/Sub's rules: year, month, day, hour,
// minute and second appear once each; T, Z and +00:00 at most once; hyphens,
// underscores, colons and slashes as separators, any number of times.
func checkDatetimeFormat(f string) error {
	if f == "" {
		return nil
	}
	seen := map[string]int{}
	rest := f
	for rest != "" {
		matched := false
		for _, t := range datetimeTokens {
			if strings.HasPrefix(rest, t.token) {
				key := t.layout
				if key == "06" {
					key = "2006" // YY and YYYY are both the year
				}
				seen[key]++
				rest, matched = rest[len(t.token):], true
				break
			}
		}
		if matched {
			continue
		}
		switch {
		case strings.HasPrefix(rest, "+00:00"):
			seen["tz"]++
			rest = rest[len("+00:00"):]
		case rest[0] == 'Z':
			seen["tz"]++
			rest = rest[1:]
		case rest[0] == 'T':
			seen["T"]++
			rest = rest[1:]
		case strings.ContainsRune("-_:/", rune(rest[0])):
			rest = rest[1:]
		default:
			return fmt.Errorf("%q isn't allowed. Use YYYY, MM, DD, hh, mm, ss, T, Z, +00:00, and - _ : / between them.", rest[:1])
		}
	}
	for _, k := range []string{"2006", "01", "02", "15", "04", "05"} {
		if seen[k] != 1 {
			return fmt.Errorf("the format needs the year, month, day, hour, minute and second, each once.")
		}
	}
	if seen["tz"] > 1 || seen["T"] > 1 {
		return fmt.Errorf("T and the time zone can appear once.")
	}
	return nil
}

// formatDatetime renders t (in UTC) by a checked format ("" is the default).
func formatDatetime(format string, t time.Time) string {
	if format == "" {
		format = defaultDatetime
	}
	t = t.UTC()
	var b strings.Builder
	for rest := format; rest != ""; {
		matched := false
		for _, tok := range datetimeTokens {
			if strings.HasPrefix(rest, tok.token) {
				b.WriteString(t.Format(tok.layout))
				rest, matched = rest[len(tok.token):], true
				break
			}
		}
		if !matched {
			b.WriteByte(rest[0])
			rest = rest[1:]
		}
	}
	return b.String()
}

// objectName is <prefix><datetime>_<uuid><suffix>. A format that ends in a
// separator uses it in place of the underscore.
func objectName(c *pubsubpb.CloudStorageConfig, start time.Time, uuid string) string {
	dt := formatDatetime(c.FilenameDatetimeFormat, start)
	sep := "_"
	if f := c.FilenameDatetimeFormat; f != "" && strings.IndexByte("-_:/", f[len(f)-1]) >= 0 {
		sep, dt = dt[len(dt)-1:], dt[:len(dt)-1]
	}
	return c.FilenamePrefix + dt + sep + uuid + c.FilenameSuffix
}

// ---- Object contents ----

// textFile is each message's data followed by a newline.
func textFile(msgs []*pubsubpb.PubsubMessage) []byte {
	var b bytes.Buffer
	for _, m := range msgs {
		b.Write(m.Data)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

const (
	avroPlain = `{"type":"record","name":"PubsubMessage","namespace":"com.google.pubsub","fields":[
		{"name":"data","type":"bytes"}]}`
	avroWithMetadata = `{"type":"record","name":"PubsubMessageWithMetadata","namespace":"com.google.pubsub","fields":[
		{"name":"subscription_name","type":"string"},
		{"name":"message_id","type":"string"},
		{"name":"publish_time","type":{"type":"long","logicalType":"timestamp-micros"}},
		{"name":"attributes","type":{"type":"map","values":"string"}},
		{"name":"data","type":"bytes"}]}`
)

// metadataAttributes are a message's attributes, with its ordering key as an
// entry when it has one, which is how Pub/Sub carries it.
func metadataAttributes(m *pubsubpb.PubsubMessage) map[string]string {
	out := map[string]string{}
	for k, v := range m.Attributes {
		out[k] = v
	}
	if m.OrderingKey != "" {
		out["ordering_key"] = m.OrderingKey
	}
	return out
}

// avroFile is an Avro container file of the messages. topicSchema, when
// set, is the topic's schema and decode turns a message into a value of it;
// otherwise the records are Pub/Sub's own (with metadata when asked).
func avroFile(subName string, cfg *pubsubpb.CloudStorageConfig_AvroConfig, msgs []*pubsubpb.PubsubMessage, topicSchema avro.Schema, decode func(*pubsubpb.PubsubMessage) (any, error)) ([]byte, error) {
	schema, err := avroOutputSchema(cfg, topicSchema)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc, err := ocf.NewEncoder(schema, &buf)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		var v any
		switch {
		case topicSchema != nil:
			if v, err = decode(m); err != nil {
				return nil, err
			}
		default:
			v = map[string]any{"data": m.Data}
		}
		if cfg.WriteMetadata {
			record, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("Avro message with metadata must be a record")
			}
			record["subscription_name"] = subName
			record["message_id"] = m.MessageId
			record["publish_time"] = m.PublishTime.AsTime()
			record["attributes"] = metadataAttributes(m)
		}
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func avroOutputSchema(cfg *pubsubpb.CloudStorageConfig_AvroConfig, topicSchema avro.Schema) (string, error) {
	if topicSchema == nil {
		if cfg.WriteMetadata {
			return avroWithMetadata, nil
		}
		return avroPlain, nil
	}
	raw, err := json.Marshal(topicSchema)
	if err != nil {
		return "", err
	}
	if cfg.WriteMetadata {
		return withAvroMetadata(topicSchema, raw)
	}
	return string(raw), nil
}

// withAvroMetadata appends Pub/Sub's fields to the topic's root record.
func withAvroMetadata(schema avro.Schema, raw []byte) (string, error) {
	record, ok := schema.(*avro.RecordSchema)
	if !ok {
		return "", fmt.Errorf("write_metadata with use_topic_schema requires an Avro record")
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(raw, &spec); err != nil {
		return "", err
	}
	var fields []json.RawMessage
	if err := json.Unmarshal(spec["fields"], &fields); err != nil {
		return "", err
	}
	metadata := avro.MustParse(avroWithMetadata).(*avro.RecordSchema)
	for _, field := range metadata.Fields() {
		if field.Name() == "data" {
			continue
		}
		for _, existing := range record.Fields() {
			if existing.Name() == field.Name() {
				return "", fmt.Errorf("topic schema field %q conflicts with Pub/Sub metadata", field.Name())
			}
		}
		rawField, err := json.Marshal(field)
		if err != nil {
			return "", err
		}
		fields = append(fields, rawField)
	}
	spec["fields"], _ = json.Marshal(fields)
	merged, err := json.Marshal(spec)
	return string(merged), err
}

// ---- BigQuery rows ----

// schemaMismatch is a message the table can't take: it stays in the
// subscription, and the subscription reports SCHEMA_MISMATCH.
type schemaMismatch struct{ msg string }

func (e schemaMismatch) Error() string { return e.msg }

func findColumn(cols []bigquery.Column, name string) (bigquery.Column, bool) {
	for _, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return c, true
		}
	}
	return bigquery.Column{}, false
}

// bqRow is the row a message becomes in a table with cols. fields is the
// message as a JSON object when the subscription takes its columns from the
// topic's schema or from the table (use_topic_schema, use_table_schema);
// otherwise the row has the data column. Fields no column has are dropped
// with drop_unknown_fields, and a mismatch otherwise.
func bqRow(cfg *pubsubpb.BigQueryConfig, subName string, cols []bigquery.Column, m *pubsubpb.PubsubMessage, fields map[string]any) (map[string]any, error) {
	row := map[string]any{}
	if cfg.UseTopicSchema || cfg.UseTableSchema {
		for k, v := range fields {
			c, ok := findColumn(cols, k)
			if !ok {
				if cfg.DropUnknownFields {
					continue
				}
				return nil, schemaMismatch{fmt.Sprintf("The message has the field %q, which table %s lacks. Add the column, or turn on drop_unknown_fields.", k, cfg.Table)}
			}
			row[c.Name] = v
		}
	} else {
		c, ok := findColumn(cols, "data")
		if !ok {
			return nil, schemaMismatch{fmt.Sprintf("Table %s has no data column. Add one of type STRING, BYTES or JSON, or use the topic's or the table's schema.", cfg.Table)}
		}
		switch c.Type {
		case "BYTES":
			row[c.Name] = base64.StdEncoding.EncodeToString(m.Data)
		case "STRING":
			row[c.Name] = string(m.Data)
		case "JSON":
			if !json.Valid(m.Data) {
				return nil, schemaMismatch{fmt.Sprintf("The data column of %s is JSON, and message %s isn't.", cfg.Table, m.MessageId)}
			}
			row[c.Name] = string(m.Data)
		default:
			return nil, schemaMismatch{fmt.Sprintf("The data column of %s is %s. It needs to be STRING, BYTES or JSON.", cfg.Table, c.Type)}
		}
	}
	if cfg.WriteMetadata {
		attrs, _ := json.Marshal(metadataAttributes(m))
		for name, v := range map[string]any{
			"subscription_name": subName,
			"message_id":        m.MessageId,
			"publish_time":      m.PublishTime.AsTime().Format(time.RFC3339Nano),
			"attributes":        string(attrs),
		} {
			c, ok := findColumn(cols, name)
			if !ok {
				return nil, schemaMismatch{fmt.Sprintf("Table %s has no %s column, which write_metadata needs.", cfg.Table, name)}
			}
			row[c.Name] = v
		}
	}
	return row, nil
}

// ---- Topic schema values ----

// jsonToAvro turns a value in Avro's JSON encoding into the Go value the
// Avro library encodes for the schema: unions lose their wrapper, bytes
// become []byte, numbers get their type.
func jsonToAvro(s avro.Schema, v any) (any, error) {
	s = resolve(s)
	bad := func() (any, error) { return nil, fmt.Errorf("a value doesn't fit the Avro type %s", s.Type()) }
	switch t := s.(type) {
	case *avro.PrimitiveSchema:
		switch t.Type() {
		case avro.Boolean, avro.String:
			return v, nil
		case avro.Bytes:
			str, ok := v.(string)
			if !ok {
				return bad()
			}
			b := make([]byte, 0, len(str))
			for _, r := range str {
				b = append(b, byte(r))
			}
			return b, nil
		case avro.Int, avro.Long, avro.Float, avro.Double:
			n, ok := v.(json.Number)
			if !ok {
				return bad()
			}
			switch t.Type() {
			case avro.Int:
				i, err := n.Int64()
				return int(i), err
			case avro.Long:
				return n.Int64()
			case avro.Float:
				f, err := n.Float64()
				return float32(f), err
			}
			return n.Float64()
		case avro.Null:
			return nil, nil
		}
	case *avro.NullSchema:
		return nil, nil
	case *avro.EnumSchema:
		return v, nil
	case *avro.FixedSchema:
		str, _ := v.(string)
		return jsonToAvro(avro.NewPrimitiveSchema(avro.Bytes, nil), str)
	case *avro.ArraySchema:
		arr, ok := v.([]any)
		if !ok {
			return bad()
		}
		out := make([]any, len(arr))
		for i, e := range arr {
			var err error
			if out[i], err = jsonToAvro(t.Items(), e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case *avro.MapSchema:
		obj, ok := v.(map[string]any)
		if !ok {
			return bad()
		}
		out := map[string]any{}
		for k, e := range obj {
			var err error
			if out[k], err = jsonToAvro(t.Values(), e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case *avro.RecordSchema:
		obj, ok := v.(map[string]any)
		if !ok {
			return bad()
		}
		out := map[string]any{}
		for _, f := range t.Fields() {
			e, present := obj[f.Name()]
			if !present {
				continue
			}
			var err error
			if out[f.Name()], err = jsonToAvro(f.Type(), e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case *avro.UnionSchema:
		if v == nil {
			return nil, nil
		}
		obj, ok := v.(map[string]any)
		if !ok || len(obj) != 1 {
			return bad()
		}
		for key, e := range obj {
			for _, branch := range t.Types() {
				if unionKey(branch) == key || shortName(unionKey(branch)) == key {
					return jsonToAvro(branch, e)
				}
			}
		}
	}
	return bad()
}

// asJSONObject turns a decoded value into the JSON object a table row takes.
func asJSONObject(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var out map[string]any
	if err := d.Decode(&out); err != nil {
		return nil, fmt.Errorf("the message isn't a record: %v", err)
	}
	return out, nil
}

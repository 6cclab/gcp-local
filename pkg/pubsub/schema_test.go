package pubsub

import (
	"strings"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	encJSON   = pubsubpb.Encoding_JSON
	encBinary = pubsubpb.Encoding_BINARY
)

const avroOrder = `{
  "type": "record", "name": "Order", "namespace": "shop",
  "fields": [
    {"name": "id", "type": "string"},
    {"name": "qty", "type": "int"},
    {"name": "note", "type": ["null", "string"], "default": null},
    {"name": "tags", "type": {"type": "array", "items": "string"}},
    {"name": "kind", "type": {"type": "enum", "name": "Kind", "symbols": ["NEW", "RETURN"]}}
  ]
}`

func mustCompile(t *testing.T, typ pubsubpb.Schema_Type, def string) validator {
	t.Helper()
	v, err := compileSchema(&pubsubpb.Schema{Type: typ, Definition: def})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return v
}

func TestAvroJSON(t *testing.T) {
	v := mustCompile(t, pubsubpb.Schema_AVRO, avroOrder)
	for _, tc := range []struct {
		name, msg, wantErr string
	}{
		{"valid", `{"id":"a","qty":2,"tags":["x"],"kind":"NEW"}`, ""},
		{"union branch by name", `{"id":"a","qty":2,"note":{"string":"hi"},"tags":[],"kind":"RETURN"}`, ""},
		{"null union", `{"id":"a","qty":2,"note":null,"tags":[],"kind":"NEW"}`, ""},
		{"missing field", `{"id":"a","tags":[],"kind":"NEW"}`, `field "qty" is missing`},
		{"wrong type", `{"id":"a","qty":"two","tags":[],"kind":"NEW"}`, "expected an integer"},
		{"int out of range", `{"id":"a","qty":3000000000,"tags":[],"kind":"NEW"}`, "in range for int"},
		{"fractional int", `{"id":"a","qty":1.5,"tags":[],"kind":"NEW"}`, "expected an integer"},
		{"bad enum symbol", `{"id":"a","qty":1,"tags":[],"kind":"OLD"}`, `"OLD" isn't a symbol`},
		{"untagged union value", `{"id":"a","qty":1,"note":"hi","tags":[],"kind":"NEW"}`, "one key naming the union branch"},
		{"wrong union branch", `{"id":"a","qty":1,"note":{"int":1},"tags":[],"kind":"NEW"}`, `"int" isn't a branch`},
		{"bad array item", `{"id":"a","qty":1,"tags":[1],"kind":"NEW"}`, "tags[0]: expected a string"},
		{"not JSON", `nope`, "invalid character"},
		{"trailing JSON", `{"id":"a","qty":1,"tags":[],"kind":"NEW"} {}`, "extra data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := v.validate([]byte(tc.msg), encJSON)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("want valid, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
			if err != nil && !strings.HasPrefix(err.Error(), "Message failed schema validation") {
				t.Errorf("error shape: %v", err)
			}
		})
	}
}

func TestAvroBinary(t *testing.T) {
	v := mustCompile(t, pubsubpb.Schema_AVRO, avroOrder)
	// id "a", qty 2, note null (union index 0), tags [] (0 blocks), kind index 1.
	valid := []byte{0x02, 'a', 0x04, 0x00, 0x00, 0x02}
	if err := v.validate(valid, encBinary); err != nil {
		t.Fatalf("valid: %v", err)
	}
	// note "hi": union index 1, then the string.
	withNote := []byte{0x02, 'a', 0x04, 0x02, 0x04, 'h', 'i', 0x00, 0x00}
	if err := v.validate(withNote, encBinary); err != nil {
		t.Fatalf("with note: %v", err)
	}
	// tags ["x"]: block of 1, "x", end block.
	withTags := []byte{0x02, 'a', 0x04, 0x00, 0x02, 0x02, 'x', 0x00, 0x00}
	if err := v.validate(withTags, encBinary); err != nil {
		t.Fatalf("with tags: %v", err)
	}
	for name, data := range map[string][]byte{
		"truncated":      valid[:4],
		"trailing bytes": append(append([]byte{}, valid...), 0x01),
		"enum index":     {0x02, 'a', 0x04, 0x00, 0x00, 0x06},
		"union index":    {0x02, 'a', 0x04, 0x08, 0x00, 0x00},
		"empty":          {},
	} {
		if err := v.validate(data, encBinary); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestAvroMapFixedAndNesting(t *testing.T) {
	v := mustCompile(t, pubsubpb.Schema_AVRO, `{"type":"record","name":"R","fields":[
		{"name":"m","type":{"type":"map","values":"long"}},
		{"name":"f","type":{"type":"fixed","name":"F","size":2}},
		{"name":"child","type":["null","R"],"default":null}]}`)
	if err := v.validate([]byte(`{"m":{"a":1},"f":"ab","child":{"R":{"m":{},"f":"cd"}}}`), encJSON); err != nil {
		t.Errorf("valid JSON: %v", err)
	}
	if err := v.validate([]byte(`{"m":{"a":"x"},"f":"ab"}`), encJSON); err == nil {
		t.Error("map value of the wrong type")
	}
	if err := v.validate([]byte(`{"m":{},"f":"abc"}`), encJSON); err == nil {
		t.Error("fixed of the wrong size")
	}
	// m {"a": 1}: block of 1, key "a", long 1, end; f "ab"; child null.
	if err := v.validate([]byte{0x02, 0x02, 'a', 0x02, 0x00, 'a', 'b', 0x00}, encBinary); err != nil {
		t.Errorf("valid binary: %v", err)
	}
	if err := v.validate([]byte{0x02, 0x02, 'a', 0x02, 0x00, 'a'}, encBinary); err == nil {
		t.Error("truncated fixed")
	}
}

func TestCompileRejectsBadDefinitions(t *testing.T) {
	for name, sc := range map[string]*pubsubpb.Schema{
		"avro syntax":    {Type: pubsubpb.Schema_AVRO, Definition: `{"type":"record"`},
		"avro type":      {Type: pubsubpb.Schema_AVRO, Definition: `{"type":"nope"}`},
		"avro empty":     {Type: pubsubpb.Schema_AVRO},
		"proto syntax":   {Type: pubsubpb.Schema_PROTOCOL_BUFFER, Definition: `message {`},
		"proto no msg":   {Type: pubsubpb.Schema_PROTOCOL_BUFFER, Definition: `syntax = "proto3";`},
		"proto import":   {Type: pubsubpb.Schema_PROTOCOL_BUFFER, Definition: `syntax = "proto3"; import "other.proto"; message M {}`},
		"proto empty":    {Type: pubsubpb.Schema_PROTOCOL_BUFFER},
		"unspecified":    {Definition: `"string"`},
		"compiled bytes": {Type: pubsubpb.Schema_PROTOCOL_BUFFER, Configuration: &pubsubpb.Schema_CompiledProtoSchema{CompiledProtoSchema: &pubsubpb.CompiledProtoSchema{RootMessage: "M", CompiledBytes: []byte("junk")}}},
	} {
		if _, err := compileSchema(sc); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

const protoOrder = `
syntax = "proto3";
package shop;
message Order {
  string id = 1;
  int32 qty = 2;
}
message Other { string x = 1; }`

func TestProtoSource(t *testing.T) {
	v := mustCompile(t, pubsubpb.Schema_PROTOCOL_BUFFER, protoOrder)
	for _, tc := range []struct {
		name string
		enc  pubsubpb.Encoding
		msg  []byte
		ok   bool
	}{
		{"valid JSON", encJSON, []byte(`{"id":"a","qty":2}`), true},
		{"unknown JSON field", encJSON, []byte(`{"id":"a","color":"red"}`), false},
		{"wrong JSON type", encJSON, []byte(`{"id":"a","qty":"many"}`), false},
		{"valid binary", encBinary, []byte{0x0a, 0x01, 'a', 0x10, 0x02}, true},
		{"empty binary is a proto3 message", encBinary, nil, true},
		{"truncated binary", encBinary, []byte{0x0a, 0x05, 'a'}, false},
		{"unspecified encoding", pubsubpb.Encoding_ENCODING_UNSPECIFIED, []byte(`{}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := v.validate(tc.msg, tc.enc)
			if (err == nil) != tc.ok {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
		})
	}
}

// The first message the definition declares is the one validated against.
func TestProtoValidatesFirstMessage(t *testing.T) {
	v := mustCompile(t, pubsubpb.Schema_PROTOCOL_BUFFER, protoOrder)
	if err := v.validate([]byte(`{"x":"y"}`), encJSON); err == nil {
		t.Error(`a field of the second message "Other" should be unknown to Order`)
	}
}

func TestProtoRequiredFields(t *testing.T) {
	v := mustCompile(t, pubsubpb.Schema_PROTOCOL_BUFFER, `syntax = "proto2"; message M { required string id = 1; optional int32 n = 2; }`)
	if err := v.validate([]byte{0x10, 0x01}, encBinary); err == nil {
		t.Error("a missing required field")
	}
	if err := v.validate([]byte{0x0a, 0x01, 'a'}, encBinary); err != nil {
		t.Errorf("required field present: %v", err)
	}
}

func TestCompiledProtoSchema(t *testing.T) {
	fd := &descriptorpb.FileDescriptorProto{
		Name: proto.String("shop.proto"), Package: proto.String("shop"), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("Order"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("id"), JsonName: proto.String("id"), Number: proto.Int32(1),
				Type:  descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			}},
		}},
	}
	if _, err := protodesc.NewFile(fd, nil); err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{fd}})
	if err != nil {
		t.Fatal(err)
	}
	sc := func(root string) *pubsubpb.Schema {
		return &pubsubpb.Schema{Type: pubsubpb.Schema_PROTOCOL_BUFFER, Configuration: &pubsubpb.Schema_CompiledProtoSchema{
			CompiledProtoSchema: &pubsubpb.CompiledProtoSchema{RootMessage: root, CompiledBytes: b}}}
	}
	v, err := compileSchema(sc("shop.Order"))
	if err != nil {
		t.Fatal(err)
	}
	if err := v.validate([]byte(`{"id":"a"}`), encJSON); err != nil {
		t.Errorf("valid: %v", err)
	}
	if err := v.validate([]byte(`{"nope":1}`), encJSON); err == nil {
		t.Error("unknown field")
	}
	if _, err := compileSchema(sc("shop.Missing")); err == nil {
		t.Error("a missing root message")
	}
}

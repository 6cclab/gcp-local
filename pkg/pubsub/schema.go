package pubsub

// Schema validation: pure functions from a schema definition and a message to
// "valid" or a reason. No I/O, so they're unit-tested directly.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/bufbuild/protocompile"
	"github.com/hamba/avro/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// validator checks one message against one compiled schema.
type validator interface {
	validate(data []byte, enc pubsubpb.Encoding) error
	// decode returns a message as a Go value of the schema (for export).
	decode(data []byte, enc pubsubpb.Encoding) (any, error)
}

// compileSchema parses a schema's definition (Avro JSON, or .proto source), or
// its compiled form for Protocol Buffer schemas.
func compileSchema(sc *pubsubpb.Schema) (validator, error) {
	switch sc.GetType() {
	case pubsubpb.Schema_AVRO:
		if sc.GetDefinition() == "" {
			return nil, errors.New("The Avro schema definition is empty.")
		}
		parsed, err := avro.Parse(sc.GetDefinition())
		if err != nil {
			return nil, fmt.Errorf("Invalid Avro schema definition: %v.", err)
		}
		return avroValidator{parsed}, nil
	case pubsubpb.Schema_PROTOCOL_BUFFER:
		if c := sc.GetCompiledProtoSchema(); c != nil {
			return compileProtoSet(c)
		}
		if sc.GetDefinition() == "" {
			return nil, errors.New("The Protocol Buffer schema definition is empty.")
		}
		return compileProtoSource(sc.GetDefinition())
	}
	return nil, errors.New("The schema type must be PROTOCOL_BUFFER or AVRO.")
}

func schemaMessageError(cause error) error {
	return fmt.Errorf("Message failed schema validation: %v", strings.TrimSuffix(cause.Error(), "."))
}

// ---- Protocol Buffers ----

type protoValidator struct {
	msg protoreflect.MessageDescriptor
}

func compileProtoSource(src string) (validator, error) {
	const file = "schema.proto"
	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{
			Accessor: func(path string) (io.ReadCloser, error) {
				if path == file {
					return io.NopCloser(strings.NewReader(src)), nil
				}
				return nil, fmt.Errorf("imports of %q aren't supported", path)
			},
		}),
	}
	res, err := compiler.Compile(context.Background(), file)
	if err != nil {
		return nil, fmt.Errorf("Invalid Protocol Buffer schema definition: %v.", strings.TrimSuffix(err.Error(), "."))
	}
	msgs := res.FindFileByPath(file).Messages()
	if msgs.Len() == 0 {
		return nil, errors.New("Invalid Protocol Buffer schema definition: it declares no message.")
	}
	// Pub/Sub validates against the first message the definition declares.
	return protoValidator{msgs.Get(0)}, nil
}

func compileProtoSet(c *pubsubpb.CompiledProtoSchema) (validator, error) {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(c.GetCompiledBytes(), &set); err != nil {
		return nil, fmt.Errorf("Invalid compiled Protocol Buffer schema: %v.", err)
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return nil, fmt.Errorf("Invalid compiled Protocol Buffer schema: %v.", err)
	}
	d, err := files.FindDescriptorByName(protoreflect.FullName(c.GetRootMessage()))
	if err != nil {
		return nil, fmt.Errorf("The root message %q isn't in the compiled schema.", c.GetRootMessage())
	}
	md, ok := d.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, fmt.Errorf("The root message %q isn't a message.", c.GetRootMessage())
	}
	return protoValidator{md}, nil
}

func (v protoValidator) validate(data []byte, enc pubsubpb.Encoding) error {
	m := dynamicpb.NewMessage(v.msg)
	var err error
	switch enc {
	case pubsubpb.Encoding_JSON:
		err = protojson.Unmarshal(data, m)
	case pubsubpb.Encoding_BINARY:
		err = proto.Unmarshal(data, m)
	default:
		return errUnknownEncoding
	}
	if err != nil {
		return schemaMessageError(err)
	}
	return nil
}

var errUnknownEncoding = errors.New("The encoding must be JSON or BINARY.")

// ---- Avro ----

type avroValidator struct{ schema avro.Schema }

func (v avroValidator) validate(data []byte, enc pubsubpb.Encoding) error {
	var err error
	switch enc {
	case pubsubpb.Encoding_JSON:
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var val any
		if err = dec.Decode(&val); err == nil && dec.More() {
			err = errors.New("extra data after the JSON value")
		}
		if err == nil {
			err = checkAvroJSON(v.schema, val, "$")
		}
	case pubsubpb.Encoding_BINARY:
		r := &avroReader{b: data}
		if err = r.value(v.schema); err == nil && len(r.b) > 0 {
			err = fmt.Errorf("%d unread bytes after the value", len(r.b))
		}
	default:
		return errUnknownEncoding
	}
	if err != nil {
		return schemaMessageError(err)
	}
	return nil
}

// resolve follows references to named types.
func resolve(s avro.Schema) avro.Schema {
	if ref, ok := s.(*avro.RefSchema); ok {
		return ref.Schema()
	}
	return s
}

// checkAvroJSON checks a decoded JSON value against a schema, using Avro's
// JSON encoding: a union value is an object with one key, the branch's type.
func checkAvroJSON(s avro.Schema, v any, path string) error {
	s = resolve(s)
	bad := func(want string) error { return fmt.Errorf("%s: expected %s", path, want) }
	switch t := s.(type) {
	case *avro.NullSchema:
		if v != nil {
			return bad("null")
		}
	case *avro.PrimitiveSchema:
		switch t.Type() {
		case avro.Boolean:
			if _, ok := v.(bool); !ok {
				return bad("a boolean")
			}
		case avro.String, avro.Bytes:
			if _, ok := v.(string); !ok {
				return bad("a string")
			}
		case avro.Int, avro.Long:
			n, ok := v.(json.Number)
			if !ok {
				return bad("an integer")
			}
			i, err := n.Int64()
			if err != nil || (t.Type() == avro.Int && (i < math.MinInt32 || i > math.MaxInt32)) {
				return bad("an integer in range for " + string(t.Type()))
			}
		case avro.Float, avro.Double:
			if _, ok := v.(json.Number); !ok {
				return bad("a number")
			}
		}
	case *avro.EnumSchema:
		str, ok := v.(string)
		if !ok {
			return bad("an enum symbol")
		}
		for _, sym := range t.Symbols() {
			if sym == str {
				return nil
			}
		}
		return fmt.Errorf("%s: %q isn't a symbol of %s", path, str, t.Name())
	case *avro.FixedSchema:
		str, ok := v.(string)
		if !ok || len(str) != t.Size() {
			return bad(fmt.Sprintf("a string of %d characters", t.Size()))
		}
	case *avro.ArraySchema:
		arr, ok := v.([]any)
		if !ok {
			return bad("an array")
		}
		for i, e := range arr {
			if err := checkAvroJSON(t.Items(), e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case *avro.MapSchema:
		obj, ok := v.(map[string]any)
		if !ok {
			return bad("an object")
		}
		for k, e := range obj {
			if err := checkAvroJSON(t.Values(), e, path+"."+k); err != nil {
				return err
			}
		}
	case *avro.RecordSchema:
		obj, ok := v.(map[string]any)
		if !ok {
			return bad("an object")
		}
		for _, f := range t.Fields() {
			e, present := obj[f.Name()]
			if !present {
				if f.HasDefault() {
					continue
				}
				return fmt.Errorf("%s: field %q is missing", path, f.Name())
			}
			if err := checkAvroJSON(f.Type(), e, path+"."+f.Name()); err != nil {
				return err
			}
		}
	case *avro.UnionSchema:
		if v == nil {
			if t.Contains(avro.Null) {
				return nil
			}
			return bad("a union branch")
		}
		obj, ok := v.(map[string]any)
		if !ok || len(obj) != 1 {
			return bad("an object with one key naming the union branch")
		}
		for key, e := range obj {
			for _, branch := range t.Types() {
				if unionKey(branch) == key || shortName(unionKey(branch)) == key {
					return checkAvroJSON(branch, e, path+"."+key)
				}
			}
			return fmt.Errorf("%s: %q isn't a branch of the union", path, key)
		}
	default:
		return fmt.Errorf("%s: unsupported schema type %s", path, s.Type())
	}
	return nil
}

func unionKey(s avro.Schema) string {
	s = resolve(s)
	if n, ok := s.(avro.NamedSchema); ok {
		return n.FullName()
	}
	return string(s.Type())
}

func shortName(full string) string { return full[strings.LastIndex(full, ".")+1:] }

// avroReader walks Avro's binary encoding, which has no framing: a value is
// valid when the schema consumes it without running out of bytes.
type avroReader struct{ b []byte }

var errShort = errors.New("the data ends before the value does")

func (r *avroReader) take(n int64) ([]byte, error) {
	if n < 0 || n > int64(len(r.b)) {
		return nil, errShort
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out, nil
}

func (r *avroReader) long() (int64, error) {
	u, n := binary.Uvarint(r.b)
	if n <= 0 {
		return 0, errShort
	}
	r.b = r.b[n:]
	return int64(u>>1) ^ -int64(u&1), nil
}

func (r *avroReader) value(s avro.Schema) error {
	s = resolve(s)
	switch t := s.(type) {
	case *avro.NullSchema:
		return nil
	case *avro.PrimitiveSchema:
		switch t.Type() {
		case avro.Boolean:
			b, err := r.take(1)
			if err == nil && b[0] > 1 {
				err = errors.New("a boolean must be 0 or 1")
			}
			return err
		case avro.Int, avro.Long:
			_, err := r.long()
			return err
		case avro.Float:
			_, err := r.take(4)
			return err
		case avro.Double:
			_, err := r.take(8)
			return err
		default: // string, bytes
			n, err := r.long()
			if err != nil {
				return err
			}
			_, err = r.take(n)
			return err
		}
	case *avro.EnumSchema:
		i, err := r.long()
		if err != nil {
			return err
		}
		if i < 0 || i >= int64(len(t.Symbols())) {
			return fmt.Errorf("enum index %d is out of range for %s", i, t.Name())
		}
	case *avro.FixedSchema:
		_, err := r.take(int64(t.Size()))
		return err
	case *avro.ArraySchema:
		return r.blocks(false, t.Items())
	case *avro.MapSchema:
		return r.blocks(true, t.Values())
	case *avro.RecordSchema:
		for _, f := range t.Fields() {
			if err := r.value(f.Type()); err != nil {
				return err
			}
		}
	case *avro.UnionSchema:
		i, err := r.long()
		if err != nil {
			return err
		}
		if i < 0 || i >= int64(len(t.Types())) {
			return fmt.Errorf("union index %d is out of range", i)
		}
		return r.value(t.Types()[i])
	default:
		return fmt.Errorf("unsupported schema type %s", s.Type())
	}
	return nil
}

// blocks reads an array's or map's blocks: a count (a negative count is
// followed by the block's byte size), then that many items, until a zero count.
func (r *avroReader) blocks(isMap bool, item avro.Schema) error {
	for {
		n, err := r.long()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if n < 0 {
			n = -n
			if _, err := r.long(); err != nil {
				return err
			}
		}
		if n > 1<<20 {
			return errors.New("a block holds too many items")
		}
		for ; n > 0; n-- {
			if isMap {
				l, err := r.long()
				if err != nil {
					return err
				}
				if _, err := r.take(l); err != nil {
					return err
				}
			}
			if err := r.value(item); err != nil {
				return err
			}
		}
	}
}

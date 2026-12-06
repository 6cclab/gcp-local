package pubsub

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/hamba/avro/v2"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// protoAvroSchema builds an Avro record from a protobuf message descriptor.
// Presence becomes a nullable field and repeated fields become arrays.
func protoAvroSchema(message protoreflect.MessageDescriptor) (avro.Schema, error) {
	seen := map[protoreflect.FullName]bool{}
	var record func(protoreflect.MessageDescriptor) any
	scalar := func(f protoreflect.FieldDescriptor) any {
		switch f.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind:
			return record(f.Message())
		case protoreflect.EnumKind:
			e := f.Enum()
			if seen[e.FullName()] {
				return string(e.FullName())
			}
			seen[e.FullName()] = true
			symbols := make([]string, e.Values().Len())
			for i := range symbols {
				symbols[i] = string(e.Values().Get(i).Name())
			}
			return map[string]any{"type": "enum", "name": string(e.FullName()), "symbols": symbols}
		default:
			return protoAvroPrimitive(f.Kind())
		}
	}
	record = func(m protoreflect.MessageDescriptor) any {
		if seen[m.FullName()] {
			return string(m.FullName())
		}
		seen[m.FullName()] = true
		fields := make([]map[string]any, 0, m.Fields().Len())
		for i := 0; i < m.Fields().Len(); i++ {
			f := m.Fields().Get(i)
			field := map[string]any{"name": string(f.Name())}
			switch {
			case f.IsMap():
				field["type"] = map[string]any{"type": "map", "values": scalar(f.MapValue())}
			case f.IsList():
				field["type"] = map[string]any{"type": "array", "items": scalar(f)}
			case f.HasPresence() && f.Cardinality() != protoreflect.Required:
				field["type"] = []any{"null", scalar(f)}
				field["default"] = nil
			default:
				field["type"] = scalar(f)
			}
			fields = append(fields, field)
		}
		return map[string]any{"type": "record", "name": string(m.FullName()), "fields": fields}
	}
	raw, err := json.Marshal(record(message))
	if err != nil {
		return nil, err
	}
	return avro.ParseBytes(raw)
}

func protoAvroPrimitive(kind protoreflect.Kind) string {
	switch kind {
	case protoreflect.BoolKind:
		return "boolean"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return "int"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind, protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "long"
	case protoreflect.FloatKind:
		return "float"
	case protoreflect.DoubleKind:
		return "double"
	case protoreflect.BytesKind:
		return "bytes"
	default:
		// Avro has no unsigned long. Decimal text preserves the full uint64 range.
		return "string"
	}
}

func protoAvroRecord(m protoreflect.Message) (map[string]any, error) {
	out := make(map[string]any, m.Descriptor().Fields().Len())
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		var value any
		var err error
		switch {
		case f.IsMap():
			items := map[string]any{}
			m.Get(f).Map().Range(func(key protoreflect.MapKey, element protoreflect.Value) bool {
				items[key.String()], err = protoAvroValue(f.MapValue(), element)
				return err == nil
			})
			value = items
		case f.IsList():
			list := m.Get(f).List()
			items := make([]any, list.Len())
			for j := range items {
				items[j], err = protoAvroValue(f, list.Get(j))
				if err != nil {
					break
				}
			}
			value = items
		case f.HasPresence() && !m.Has(f):
			value = nil
		default:
			value, err = protoAvroValue(f, m.Get(f))
		}
		if err != nil {
			return nil, err
		}
		if value != nil && !f.IsMap() && !f.IsList() && f.HasPresence() && f.Cardinality() != protoreflect.Required {
			branch := protoAvroPrimitive(f.Kind())
			switch f.Kind() {
			case protoreflect.MessageKind, protoreflect.GroupKind:
				branch = string(f.Message().FullName())
			case protoreflect.EnumKind:
				branch = string(f.Enum().FullName())
			}
			value = map[string]any{branch: value}
		}
		out[string(f.Name())] = value
	}
	return out, nil
}

func protoAvroValue(f protoreflect.FieldDescriptor, value protoreflect.Value) (any, error) {
	switch f.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return protoAvroRecord(value.Message())
	case protoreflect.EnumKind:
		symbol := f.Enum().Values().ByNumber(value.Enum())
		if symbol == nil {
			return nil, fmt.Errorf("unknown enum number %d for %s", value.Enum(), f.FullName())
		}
		return string(symbol.Name()), nil
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return int64(value.Uint()), nil
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(value.Uint(), 10), nil
	case protoreflect.BytesKind:
		return append([]byte{}, value.Bytes()...), nil
	default:
		return value.Interface(), nil
	}
}

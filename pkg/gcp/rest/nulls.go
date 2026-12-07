package rest

import (
	"bytes"
	"encoding/json"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// dropNullElements removes null elements from the arrays of repeated fields,
// which Google's JSON transcoding accepts and protojson refuses: the Google
// provider sends "nodeAffinities": [null] in every google_compute_instance.
// Lists of google.protobuf.Value keep theirs, since null is a value there.
// A body without "null" in it is returned as it is.
func dropNullElements(data []byte, md protoreflect.MessageDescriptor) ([]byte, error) {
	if !bytes.Contains(data, []byte("null")) {
		return data, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return data, nil // protojson reports the syntax error
	}
	if !cleanMessage(v, md) {
		return data, nil
	}
	return json.Marshal(v)
}

// cleanMessage cleans a JSON object decoded for message md, and reports
// whether it changed anything.
func cleanMessage(v any, md protoreflect.MessageDescriptor) bool {
	obj, ok := v.(map[string]any)
	if !ok || isWellKnown(md) {
		return false
	}
	changed := false
	fields := md.Fields()
	for key, value := range obj {
		fd := fields.ByJSONName(key)
		if fd == nil {
			fd = fields.ByName(protoreflect.Name(key))
		}
		if fd == nil {
			continue
		}
		switch {
		case fd.IsList():
			list, ok := value.([]any)
			if !ok {
				continue
			}
			kept := list[:0:0]
			for _, item := range list {
				if item == nil && !isValue(fd.Message()) {
					changed = true
					continue
				}
				if fd.Message() != nil && cleanMessage(item, fd.Message()) {
					changed = true
				}
				kept = append(kept, item)
			}
			obj[key] = kept
		case fd.IsMap():
			if m, ok := value.(map[string]any); ok && fd.MapValue().Message() != nil {
				for _, item := range m {
					if cleanMessage(item, fd.MapValue().Message()) {
						changed = true
					}
				}
			}
		case fd.Message() != nil:
			if cleanMessage(value, fd.Message()) {
				changed = true
			}
		}
	}
	return changed
}

func isValue(md protoreflect.MessageDescriptor) bool {
	return md != nil && md.FullName() == "google.protobuf.Value"
}

// isWellKnown reports the types with their own JSON forms (Struct, Value,
// ListValue, Any, …), whose contents aren't fields to clean.
func isWellKnown(md protoreflect.MessageDescriptor) bool {
	return md.ParentFile().Package() == "google.protobuf"
}

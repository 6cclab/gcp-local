package expr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Object is a JSON object that keeps its keys in order and finds them
// ignoring case, as GitHub's contexts do. A matrix's key order names its
// jobs: test (ubuntu-latest, 20).
type Object struct {
	keys   []string
	values map[string]any // by lower-case key
}

// NewObject returns an empty Object.
func NewObject() *Object { return &Object{values: map[string]any{}} }

// Set sets a key's value. A key that's there already keeps its place.
func (o *Object) Set(k string, v any) {
	low := strings.ToLower(k)
	if _, found := o.values[low]; !found {
		o.keys = append(o.keys, k)
	}
	o.values[low] = v
}

// Get returns a key's value, ignoring case.
func (o *Object) Get(k string) (any, bool) {
	v, found := o.values[strings.ToLower(k)]
	return v, found
}

// Delete removes a key.
func (o *Object) Delete(k string) {
	low := strings.ToLower(k)
	if _, found := o.values[low]; !found {
		return
	}
	delete(o.values, low)
	o.keys = slices.DeleteFunc(o.keys, func(key string) bool { return strings.ToLower(key) == low })
}

// Keys returns the keys in order.
func (o *Object) Keys() []string { return slices.Clone(o.keys) }

// Len is the number of keys.
func (o *Object) Len() int { return len(o.keys) }

// Clone copies the object; its values are shared.
func (o *Object) Clone() *Object {
	c := NewObject()
	for _, k := range o.keys {
		v, _ := o.Get(k)
		c.Set(k, v)
	}
	return c
}

// Map converts the object, and objects in it, to plain maps.
func (o *Object) Map() map[string]any {
	out := make(map[string]any, len(o.keys))
	for _, k := range o.keys {
		v, _ := o.Get(k)
		out[k] = Plain(v)
	}
	return out
}

// Plain converts Objects in a value to plain maps, for code that wants
// encoding/json's shapes.
func Plain(v any) any {
	switch v := v.(type) {
	case *Object:
		return v.Map()
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = Plain(e)
		}
		return out
	}
	return v
}

// MarshalJSON writes the keys in order.
func (o *Object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		b.Write(key)
		b.WriteByte(':')
		v, _ := o.Get(k)
		data, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		b.Write(data)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// UnmarshalJSON reads an object, keeping its keys' order.
func (o *Object) UnmarshalJSON(data []byte) error {
	v, err := ParseJSON(string(data))
	if err != nil {
		return err
	}
	read, ok := v.(*Object)
	if !ok {
		return fmt.Errorf("not a JSON object: %.40s", data)
	}
	*o = *read
	return nil
}

// ParseJSON reads JSON as fromJSON does: objects as *Object, in order,
// numbers as float64.
func ParseJSON(s string) (any, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	v, err := readJSON(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("more than one JSON value in %.40q", s)
	}
	return v, nil
}

func readJSON(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := t.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := NewObject()
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return nil, err
				}
				v, err := readJSON(d)
				if err != nil {
					return nil, err
				}
				o.Set(k.(string), v)
			}
			_, err := d.Token()
			return o, err
		case '[':
			a := []any{}
			for d.More() {
				v, err := readJSON(d)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := d.Token()
			return a, err
		}
	case json.Number:
		return t.Float64()
	}
	return t, nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

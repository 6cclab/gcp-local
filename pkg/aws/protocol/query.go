package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// awsQuery: a form (in the body, or the URL query) with Action, Version and
// the input's members flattened into dotted names, and an XML response.
// Members are named by their json tag, as in the JSON protocols; a `query`
// tag overrides the name and shape where awsQuery differs:
//
//	Tags       []Tag             `json:"Tags"`                                        // Tags.member.1.Key
//	Attributes map[string]string `json:"Attributes" query:"Attribute,flat,key=Name,value=Value"` // Attribute.1.Name
//
// Options: flat (no .member / .entry level), key= and value= (map entry
// names, default key and value), member= (list item name, default member).

type fieldInfo struct {
	name      string
	flat      bool
	key       string
	value     string
	member    string
	omitempty bool
	ec2       bool
}

func fieldOf(f reflect.StructField) (fieldInfo, bool) {
	if !f.IsExported() {
		return fieldInfo{}, false
	}
	fi := fieldInfo{name: f.Name, key: "key", value: "value", member: "member"}
	if j, ok := f.Tag.Lookup("json"); ok {
		name, opts, _ := strings.Cut(j, ",")
		if name == "-" {
			return fieldInfo{}, false
		}
		if name != "" {
			fi.name = name
		}
		fi.omitempty = strings.Contains(opts, "omitempty")
	}
	if q, ok := f.Tag.Lookup("query"); ok {
		parts := strings.Split(q, ",")
		if parts[0] == "-" {
			return fieldInfo{}, false
		}
		if parts[0] != "" {
			fi.name = parts[0]
		}
		for _, p := range parts[1:] {
			k, v, _ := strings.Cut(p, "=")
			switch k {
			case "flat":
				fi.flat = true
			case "key":
				fi.key = v
			case "value":
				fi.value = v
			case "member":
				fi.member = v
			}
		}
	}
	return fi, true
}

var timeType = reflect.TypeFor[Time]()

// DecodeQuery fills the struct v points to from an awsQuery form.
func DecodeQuery(form url.Values, v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("DecodeQuery needs a pointer to a struct, got %T", v)
	}
	return decodeStruct(form, "", rv.Elem())
}

func decodeStruct(form url.Values, prefix string, v reflect.Value) error {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			if err := decodeStruct(form, prefix, v.Field(i)); err != nil {
				return err
			}
			continue
		}
		fi, ok := fieldOf(f)
		if !ok {
			continue
		}
		if err := decodeField(form, prefix+fi.name, fi, v.Field(i)); err != nil {
			return err
		}
	}
	return nil
}

// present reports whether the form has key itself or anything under it.
func present(form url.Values, key string) bool {
	if _, ok := form[key]; ok {
		return true
	}
	for k := range form {
		if strings.HasPrefix(k, key+".") {
			return true
		}
	}
	return false
}

func decodeField(form url.Values, key string, fi fieldInfo, v reflect.Value) error {
	if !present(form, key) {
		return nil
	}
	switch {
	case v.Kind() == reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		return decodeField(form, key, fi, v.Elem())
	case v.Type() == timeType:
		return v.Addr().Interface().(*Time).ParseText(form.Get(key))
	case v.Kind() == reflect.Struct:
		return decodeStruct(form, key+".", v)
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8:
		b, err := base64.StdEncoding.DecodeString(form.Get(key))
		if err != nil {
			return Invalid("%s isn't valid base64.", key)
		}
		v.SetBytes(b)
		return nil
	case v.Kind() == reflect.Slice:
		base := key + "." + fi.member + "."
		if fi.flat {
			base = key + "."
		}
		out := reflect.MakeSlice(v.Type(), 0, 0)
		for n := 1; present(form, base+strconv.Itoa(n)); n++ {
			elem := reflect.New(v.Type().Elem()).Elem()
			if err := decodeField(form, base+strconv.Itoa(n), fieldInfo{member: "member", key: "key", value: "value"}, elem); err != nil {
				return err
			}
			out = reflect.Append(out, elem)
		}
		v.Set(out)
		return nil
	case v.Kind() == reflect.Map:
		base := key + ".entry."
		if fi.flat {
			base = key + "."
		}
		m := reflect.MakeMap(v.Type())
		for n := 1; present(form, base+strconv.Itoa(n)); n++ {
			entry := base + strconv.Itoa(n) + "."
			val := reflect.New(v.Type().Elem()).Elem()
			if err := decodeField(form, entry+fi.value, fieldInfo{member: "member", key: "key", value: "value"}, val); err != nil {
				return err
			}
			m.SetMapIndex(reflect.ValueOf(form.Get(entry+fi.key)).Convert(v.Type().Key()), val)
		}
		v.Set(m)
		return nil
	}
	return setScalar(v, key, form.Get(key))
}

func setScalar(v reflect.Value, key, s string) error {
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return Invalid("%s must be true or false, not %q.", key, s)
		}
		v.SetBool(b)
	case reflect.Int, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return Invalid("%s must be a whole number, not %q.", key, s)
		}
		v.SetInt(n)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return Invalid("%s must be a number, not %q.", key, s)
		}
		v.SetFloat(f)
	default:
		return fmt.Errorf("query: can't decode %s into %s", key, v.Type())
	}
	return nil
}

// EncodeQueryXML writes v (a struct) as the members of an awsQuery result.
func EncodeQueryXML(b *bytes.Buffer, v any) {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return
		}
		rv = rv.Elem()
	}
	encodeMembers(b, rv)
}

func encodeMembers(b *bytes.Buffer, v reflect.Value) {
	encodeQueryMembers(b, v, false)
}

func encodeQueryMembers(b *bytes.Buffer, v reflect.Value, ec2 bool) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			encodeQueryMembers(b, v.Field(i), ec2)
			continue
		}
		fi, ok := fieldOf(f)
		if !ok {
			continue
		}
		fv := v.Field(i)
		if fi.omitempty && fv.IsZero() {
			continue
		}
		if ec2 {
			fi.name = f.Tag.Get("ec2xml")
			if fi.name == "" {
				continue
			}
			fi.flat = false
			fi.member = "item"
			fi.ec2 = true
		}
		encodeXMLField(b, fi.name, fi, fv)
	}
}

func hasMembers(t reflect.Type) bool {
	for i := range t.NumField() {
		if _, ok := fieldOf(t.Field(i)); ok {
			return true
		}
	}
	return false
}

func encodeXMLField(b *bytes.Buffer, name string, fi fieldInfo, v reflect.Value) {
	if v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return
		}
		encodeXMLField(b, name, fi, v.Elem())
		return
	}
	open := func(n string) { b.WriteString("<" + n + ">") }
	end := func(n string) { b.WriteString("</" + n + ">") }
	switch {
	case v.Type() == timeType:
		t := v.Interface().(Time)
		if t.IsZero() {
			return
		}
		open(name)
		b.WriteString(t.ISO())
		end(name)
	case v.Kind() == reflect.Struct:
		open(name)
		encodeQueryMembers(b, v, fi.ec2)
		end(name)
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8:
		open(name)
		b.WriteString(base64.StdEncoding.EncodeToString(v.Bytes()))
		end(name)
	case v.Kind() == reflect.Slice:
		item := fieldInfo{member: "member", key: "key", value: "value", ec2: fi.ec2}
		if fi.flat {
			for i := range v.Len() {
				encodeXMLField(b, name, item, v.Index(i))
			}
			return
		}
		open(name)
		for i := range v.Len() {
			encodeXMLField(b, fi.member, item, v.Index(i))
		}
		end(name)
	case v.Kind() == reflect.Map:
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		item := fieldInfo{member: "member", key: "key", value: "value", ec2: fi.ec2}
		if !fi.flat {
			open(name)
		}
		for _, k := range keys {
			wrap := "entry"
			if fi.flat {
				wrap = name
			}
			open(wrap)
			open(fi.key)
			xml.EscapeText(b, []byte(k.String()))
			end(fi.key)
			encodeXMLField(b, fi.value, item, v.MapIndex(k))
			end(wrap)
		}
		if !fi.flat {
			end(name)
		}
	default:
		open(name)
		xml.EscapeText(b, []byte(fmt.Sprint(v.Interface())))
		end(name)
	}
}

// QueryHandler serves a table over awsQuery. xmlns is the API's namespace,
// such as "https://iam.amazonaws.com/doc/2010-05-08/".
func QueryHandler(t *Table, xmlns string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		if err := r.ParseForm(); err != nil {
			WriteQueryError(w, xmlns, Errorf(http.StatusBadRequest, "MalformedQueryString", "Couldn't read the request: %v", err))
			return
		}
		ServeQuery(w, r, t, xmlns, r.Form)
	})
}

// ServeQuery runs the form's Action on t and writes the awsQuery response.
func ServeQuery(w http.ResponseWriter, r *http.Request, t *Table, xmlns string, form url.Values) {
	name := form.Get("Action")
	op, ok := t.Op(name)
	if !ok {
		code := "InvalidAction"
		WriteQueryError(w, xmlns, Errorf(http.StatusBadRequest, code, "aws-local doesn't emulate %s %s yet.", t.Service, name))
		return
	}
	in := op.NewInput()
	if err := DecodeQuery(form, in); err != nil {
		WriteQueryError(w, xmlns, AsError(err))
		return
	}
	out, err := op.Call(r.Context(), in)
	if err != nil {
		WriteQueryError(w, xmlns, AsError(err))
		return
	}
	var b bytes.Buffer
	b.WriteString(xml.Header)
	fmt.Fprintf(&b, `<%sResponse xmlns="%s">`, name, xmlns)
	if hasMembers(op.output) || t.NamedEmptyResults && op.output.Name() != "" {
		fmt.Fprintf(&b, "<%sResult>", name)
		EncodeQueryXML(&b, out)
		fmt.Fprintf(&b, "</%sResult>", name)
	}
	fmt.Fprintf(&b, "<ResponseMetadata><RequestId>%s</RequestId></ResponseMetadata></%sResponse>", RequestID(), name)
	w.Header().Set("Content-Type", "text/xml")
	w.Write(b.Bytes())
}

// WriteQueryError writes an awsQuery error response.
func WriteQueryError(w http.ResponseWriter, xmlns string, e *Error) {
	code := e.Code
	if e.QueryCode != "" {
		code = e.QueryCode
	}
	var b bytes.Buffer
	b.WriteString(xml.Header)
	fmt.Fprintf(&b, `<ErrorResponse xmlns="%s"><Error><Type>%s</Type><Code>`, xmlns, e.Fault())
	xml.EscapeText(&b, []byte(code))
	b.WriteString("</Code><Message>")
	xml.EscapeText(&b, []byte(e.Message))
	b.WriteString("</Message>")
	keys := make([]string, 0, len(e.Details))
	for key := range e.Details {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		encodeXMLField(&b, key, fieldInfo{member: "member", key: "key", value: "value"}, reflect.ValueOf(e.Details[key]))
	}
	fmt.Fprintf(&b, "</Error><RequestId>%s</RequestId></ErrorResponse>", RequestID())
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(e.Status)
	w.Write(b.Bytes())
}

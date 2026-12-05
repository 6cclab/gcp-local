package protocol

import (
	"bytes"
	"encoding"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
)

// RestXML binds a modeled operation to HTTP. Fields tagged httpLabel, httpQuery
// and httpHeader carry path, query and header members respectively.
func (o *Op) RestXML(namespace, root string, status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		input := o.NewInput()
		if r.Body != nil {
			err := xml.NewDecoder(r.Body).Decode(input)
			if err != nil && err != io.EOF {
				WriteRestXMLError(w, namespace, Errorf(400, "InvalidInput", "%s", err))
				return
			}
		}
		fields := reflect.ValueOf(input).Elem()
		for i := range fields.NumField() {
			tags := fields.Type().Field(i).Tag
			var value string
			switch {
			case tags.Get("httpLabel") != "":
				value = r.PathValue(tags.Get("httpLabel"))
			case tags.Get("httpQuery") != "":
				value = r.URL.Query().Get(tags.Get("httpQuery"))
			default:
				continue
			}
			if value != "" {
				if err := setXMLBinding(fields.Field(i), value); err != nil {
					WriteRestXMLError(w, namespace, Errorf(400, "InvalidInput", "%s", err))
					return
				}
			}
		}
		out, err := o.Call(r.Context(), input)
		if err != nil {
			WriteRestXMLError(w, namespace, AsError(err))
			return
		}
		body, err := marshalXML(namespace, root, out)
		if err != nil {
			WriteRestXMLError(w, namespace, AsError(err))
			return
		}
		fields = reflect.ValueOf(out).Elem()
		for i := range fields.NumField() {
			if name := fields.Type().Field(i).Tag.Get("httpHeader"); name != "" {
				w.Header().Set(name, fmt.Sprint(fields.Field(i).Interface()))
			}
		}
		w.Header().Set("Content-Type", "text/xml")
		w.Header().Set("x-amzn-requestid", RequestID())
		w.WriteHeader(status)
		w.Write(body)
	}
}

func setXMLBinding(field reflect.Value, value string) error {
	if field.Kind() == reflect.Pointer {
		field.Set(reflect.New(field.Type().Elem()))
		field = field.Elem()
	}
	if decoder, ok := field.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return decoder.UnmarshalText([]byte(value))
	}
	switch field.Kind() {
	case reflect.String:
		field.SetString(value)
	case reflect.Int, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(value, 10, field.Type().Bits())
		if err != nil {
			return err
		}
		field.SetInt(n)
	case reflect.Bool:
		b, err := strconv.ParseBool(value)
		if err != nil {
			return err
		}
		field.SetBool(b)
	default:
		return fmt.Errorf("unsupported REST XML binding %s", field.Type())
	}
	return nil
}

func marshalXML(namespace, name string, value any) ([]byte, error) {
	var body bytes.Buffer
	encoder := xml.NewEncoder(&body)
	err := encoder.EncodeElement(value, xml.StartElement{Name: xml.Name{Space: namespace, Local: name}})
	return body.Bytes(), err
}

// WriteRestXMLError encodes a wrapped restXml error.
func WriteRestXMLError(w http.ResponseWriter, namespace string, failure *Error) {
	type detail struct {
		Type, Code, Message string
		Messages            []string `xml:"Messages>Message,omitempty"`
	}
	messages, _ := failure.Details["Messages"].([]string)
	body, _ := marshalXML(namespace, "ErrorResponse", struct {
		Error     detail
		RequestId string
	}{detail{failure.Fault(), failure.Code, failure.Message, messages}, RequestID()})
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(failure.Status)
	w.Write(body)
}

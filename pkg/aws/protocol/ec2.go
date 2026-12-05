package protocol

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/http"
	"reflect"
)

const ec2Namespace = "http://ec2.amazonaws.com/doc/2016-11-15/"

// EC2Handler serves the EC2 query protocol. Its form lists are flattened,
// response members are direct children, and XML names differ from form names.
func EC2Handler(t *Table) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		if err := r.ParseForm(); err != nil {
			WriteEC2Error(w, Errorf(400, "MalformedQueryString", "Could not read the request: %v", err))
			return
		}
		name := r.Form.Get("Action")
		op, ok := t.Op(name)
		if !ok {
			WriteEC2Error(w, Errorf(400, "InvalidAction", "The action %s is not valid for this web service.", name))
			return
		}
		in := op.NewInput()
		if err := DecodeQuery(r.Form, in); err != nil {
			WriteEC2Error(w, Errorf(400, "InvalidParameterValue", "%s", AsError(err).Message))
			return
		}
		out, err := op.Call(r.Context(), in)
		if err != nil {
			WriteEC2Error(w, AsError(err))
			return
		}
		var b bytes.Buffer
		b.WriteString(xml.Header)
		fmt.Fprintf(&b, `<%sResponse xmlns="%s"><requestId>%s</requestId>`, name, ec2Namespace, RequestID())
		encodeQueryMembers(&b, reflect.ValueOf(out).Elem(), true)
		fmt.Fprintf(&b, "</%sResponse>", name)
		w.Header().Set("Content-Type", "text/xml")
		w.Write(b.Bytes())
	})
}

// WriteEC2Error writes the EC2 query error envelope.
func WriteEC2Error(w http.ResponseWriter, e *Error) {
	var b bytes.Buffer
	b.WriteString(xml.Header + "<Response><Errors><Error><Code>")
	xml.EscapeText(&b, []byte(e.Code))
	b.WriteString("</Code><Message>")
	xml.EscapeText(&b, []byte(e.Message))
	fmt.Fprintf(&b, "</Message></Error></Errors><RequestID>%s</RequestID></Response>", RequestID())
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(e.Status)
	w.Write(b.Bytes())
}

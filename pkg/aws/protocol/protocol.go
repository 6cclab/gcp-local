// Package protocol is the wire layer of aws-local's services. Each service
// registers its operations in a Table as typed handlers; codecs decode a
// protocol's request into the operation's input and encode its output:
// awsJson 1.0 and 1.1 (json.go), awsQuery (query.go), RPC v2 CBOR (cbor.go),
// and plain JSON for the
// console (Table.CallJSON). One implementation answers every protocol, so the
// console runs the same code the SDKs and Terraform do.
package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Op is one registered operation.
type Op struct {
	Name           string
	keepAuthorizer bool
	input          reflect.Type // the struct the handler takes a pointer to
	output         reflect.Type
	call           func(context.Context, any) (any, error)
}

// NewInput returns a pointer to a zero input for the operation.
func (o *Op) NewInput() any { return reflect.New(o.input).Interface() }

// Table holds a service's operations by name.
type Table struct {
	Service string // the SigV4 signing name: "sts", "iam", "sqs"
	// NamedEmptyResults makes an awsQuery response carry an empty
	// <OpResult/> when the output is a named struct with no members. SDKs
	// require that element for operations whose model has an output shape,
	// even an empty one (SES's VerifyEmailIdentity). An anonymous struct{}
	// output (no output shape) still gets none.
	NamedEmptyResults bool
	// KeepAuthorizer exposes the request authorizer to registered handlers.
	KeepAuthorizer bool
	ops            map[string]*Op
}

// NewTable returns an empty table for a service.
func NewTable(service string) *Table {
	return &Table{Service: service, ops: map[string]*Op{}}
}

// Register adds an operation. I and O are structs; the handler gets the
// decoded input and returns the output (nil for an empty one) or an error,
// a *Error for anything the caller should see as an AWS error.
func Register[I, O any](t *Table, name string, h func(context.Context, *I) (*O, error)) {
	if _, dup := t.ops[name]; dup {
		panic(t.Service + ": operation registered twice: " + name)
	}
	t.ops[name] = &Op{
		Name: name, keepAuthorizer: t.KeepAuthorizer,
		input:  reflect.TypeFor[I](),
		output: reflect.TypeFor[O](),
		call: func(ctx context.Context, in any) (any, error) {
			out, err := h(ctx, in.(*I))
			if err != nil {
				return nil, err
			}
			if out == nil {
				out = new(O)
			}
			return out, nil
		},
	}
}

// Op returns a registered operation.
func (t *Table) Op(name string) (*Op, bool) {
	o, ok := t.ops[name]
	return o, ok
}

// Names lists the operations, sorted.
func (t *Table) Names() []string {
	names := make([]string, 0, len(t.ops))
	for n := range t.ops {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Call runs an operation on an input decoded by the caller. A panic in a
// handler comes back as an internal failure rather than a dropped connection.
func (o *Op) Call(ctx context.Context, in any) (out any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panicked: %v", o.Name, r)
		}
	}()
	if err := Authorize(ctx, o.Name, in); err != nil {
		return nil, err
	}
	if !o.keepAuthorizer && HasAuthorizer(ctx) {
		ctx = WithAuthorizer(ctx, nil)
	}
	return o.call(ctx, in)
}

// CallJSON runs an operation with a plain JSON input and returns its output
// as JSON. The console calls services this way.
func (t *Table) CallJSON(ctx context.Context, name string, body []byte) ([]byte, error) {
	op, ok := t.Op(name)
	if !ok {
		return nil, Errorf(http.StatusBadRequest, "InvalidAction", "%s has no operation %s.", t.Service, name)
	}
	in := op.NewInput()
	if len(body) > 0 {
		if err := json.Unmarshal(body, in); err != nil {
			return nil, Errorf(http.StatusBadRequest, "SerializationException", "The input isn't valid for %s: %v", name, err)
		}
	}
	out, err := op.Call(ctx, in)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// Error is an AWS error: the code and message the SDKs show, and the HTTP
// status.
type Error struct {
	Status  int
	Code    string
	Message string
	// QueryCode, when set, is the code awsQuery-compatible JSON services
	// (SQS) report in the x-amzn-query-error header, which SDKs prefer:
	// "AWS.SimpleQueueService.NonExistentQueue".
	QueryCode string
	// Details contains additional members of a modeled service error.
	Details map[string]any
}

func (e *Error) wireDocument() map[string]any {
	body := map[string]any{}
	maps.Copy(body, e.Details)
	body["__type"], body["message"] = e.Code, e.Message
	return body
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Fault is "Sender" or "Receiver", as awsQuery error responses name it.
func (e *Error) Fault() string {
	if e.Status >= 500 {
		return "Receiver"
	}
	return "Sender"
}

// Errorf builds an Error.
func Errorf(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// NotFound, Invalid and Conflict are the common cases.
func NotFound(code, format string, args ...any) *Error {
	return Errorf(http.StatusNotFound, code, format, args...)
}

// Invalid is a ValidationError, the generic bad-input code.
func Invalid(format string, args ...any) *Error {
	return Errorf(http.StatusBadRequest, "ValidationError", format, args...)
}

// Conflict is a 409 with the given code.
func Conflict(code, format string, args ...any) *Error {
	return Errorf(http.StatusConflict, code, format, args...)
}

// AsError turns any error into an *Error. An unexpected one is an internal
// failure that keeps its text: aws-local runs on the caller's own machine.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Status: http.StatusInternalServerError, Code: "InternalFailure", Message: err.Error()}
}

// RequestID is a new request id for a response.
func RequestID() string { return uuid.NewString() }

// Time is a timestamp. JSON protocols send it as epoch seconds; awsQuery and
// restXml as ISO 8601. A zero Time is left out of responses.
type Time struct{ time.Time }

// At wraps t.
func At(t time.Time) Time { return Time{t.UTC()} }

// TimePtr returns a pointer to At(t), for optional members.
func TimePtr(t time.Time) *Time { v := At(t); return &v }

// MarshalJSON writes epoch seconds with milliseconds, as awsJson expects.
func (t Time) MarshalJSON() ([]byte, error) {
	sec := float64(t.UnixMilli()) / 1000
	return []byte(strconv.FormatFloat(sec, 'f', -1, 64)), nil
}

// UnmarshalJSON reads epoch seconds or a timestamp string.
func (t *Time) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		return t.ParseText(s)
	}
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil {
		return err
	}
	t.Time = time.UnixMilli(int64(f * 1000)).UTC()
	return nil
}

// MarshalText is the restXml form, which encoding/xml uses.
func (t Time) MarshalText() ([]byte, error) { return []byte(t.ISO()), nil }

// UnmarshalText reads any form ParseText does.
func (t *Time) UnmarshalText(b []byte) error { return t.ParseText(string(b)) }

// ISO is the awsQuery and restXml form.
func (t Time) ISO() string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// ParseText reads epoch seconds, ISO 8601 or an HTTP date.
func (t *Time) ParseText(s string) error {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		t.Time = time.UnixMilli(int64(f * 1000)).UTC()
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC1123, "2006-01-02T15:04:05Z0700"} {
		if v, err := time.Parse(layout, s); err == nil {
			t.Time = v.UTC()
			return nil
		}
	}
	return fmt.Errorf("%q isn't a timestamp", s)
}

// Package rest serves a gRPC service's REST API, transcoded from the
// google.api.http annotations in its proto: the same mapping Google's own
// front ends use. One implementation of the gRPC server interface then
// answers both client libraries (gRPC) and tools like Terraform (REST).
package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/genproto/googleapis/api/annotations"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

const maxBody = 16 << 20

// Mux sends gRPC requests (HTTP/2 with an application/grpc content type) to
// grpcServer and everything else to rest. The HTTP server must accept
// unencrypted HTTP/2 for gRPC clients to connect.
func Mux(grpcServer *grpc.Server, rest http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	})
}

// Authorizer checks a request after its route is matched and its message
// decoded, before the service method runs. fullMethod is the gRPC method's
// full name ("google.pubsub.v1.Publisher.Publish").
type Authorizer interface {
	Authorize(ctx context.Context, fullMethod string, in proto.Message) error
}

type authorizerKey struct{}

// WithAuthorizer returns a context that makes every Handler serving the
// request check it with a first.
func WithAuthorizer(ctx context.Context, a Authorizer) context.Context {
	return context.WithValue(ctx, authorizerKey{}, a)
}

// Handler routes REST requests to gRPC service implementations.
type Handler struct {
	// MarshalOptions lets APIs with meaningful proto3 defaults emit them in REST responses.
	MarshalOptions protojson.MarshalOptions
	// DecodeBody and EncodeBody optionally supplement the protobuf JSON schema.
	DecodeBody func([]byte, proto.Message) error
	EncodeBody func([]byte, proto.Message) ([]byte, error)
	routes     []*route
}

type route struct {
	httpMethod string
	segments   []segment
	verb       string // custom verb after ":" in the last segment, e.g. "publish"
	body       string // "*", a field name, or "" for no body
	input      protoreflect.MessageType
	call       func(context.Context, proto.Message) (proto.Message, error)
	name       string
}

// segment is a literal path segment or a variable capturing one or more segments.
type segment struct {
	literal string
	field   string   // variable: dotted field path
	pattern []string // variable: segments to match, "*" one, "**" the rest
}

// Register adds the annotated methods of a service. impl must implement the
// service's generated server interface (unary methods are called by name).
func (h *Handler) Register(sd protoreflect.ServiceDescriptor, impl any) error {
	for i := 0; i < sd.Methods().Len(); i++ {
		md := sd.Methods().Get(i)
		opts, _ := md.Options().(*descriptorpb.MethodOptions)
		rule, _ := proto.GetExtension(opts, annotations.E_Http).(*annotations.HttpRule)
		if rule == nil || md.IsStreamingClient() || md.IsStreamingServer() {
			continue
		}
		if err := h.AddRule(md, rule, impl); err != nil {
			return err
		}
	}
	return nil
}

// AddRoutes adds the annotated methods of a service, streaming ones too,
// without an implementation: the Handler can then Match requests but not
// serve them. The IAM guard uses it to find which method a request to an
// emulator's REST API is.
func (h *Handler) AddRoutes(sd protoreflect.ServiceDescriptor) error {
	for i := 0; i < sd.Methods().Len(); i++ {
		md := sd.Methods().Get(i)
		opts, _ := md.Options().(*descriptorpb.MethodOptions)
		rule, _ := proto.GetExtension(opts, annotations.E_Http).(*annotations.HttpRule)
		if rule == nil {
			continue
		}
		if err := h.AddRule(md, rule, nil); err != nil {
			return err
		}
	}
	return nil
}

var (
	servedMu sync.Mutex
	served   = map[string]bool{}
)

func noteServed(md protoreflect.MethodDescriptor) {
	servedMu.Lock()
	served[string(md.FullName())] = true
	servedMu.Unlock()
}

// Served lists the full names ("google.cloud.run.v2.Services.GetService") of
// the methods any Handler in this process has routed, sorted. Tests use it
// to check that every served method is covered by something (IAM
// enforcement).
func Served() []string {
	servedMu.Lock()
	defer servedMu.Unlock()
	var out []string
	for n := range served {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// AddRule routes an HTTP rule (and its additional bindings) to a method of
// impl. Register adds the rules annotated in the proto; AddRule covers the
// ones an API's service config adds on top (Pub/Sub serves getIamPolicy with
// GET, though google.iam.v1 annotates POST).
func (h *Handler) AddRule(md protoreflect.MethodDescriptor, rule *annotations.HttpRule, impl any) error {
	mt, err := protoregistry.GlobalTypes.FindMessageByName(md.Input().FullName())
	if err != nil {
		return fmt.Errorf("%s: %w", md.FullName(), err)
	}
	var call func(context.Context, proto.Message) (proto.Message, error)
	if impl != nil {
		fn := reflect.ValueOf(impl).MethodByName(string(md.Name()))
		if !fn.IsValid() {
			return fmt.Errorf("%T has no method %s", impl, md.Name())
		}
		call = caller(fn)
	}
	noteServed(md)
	for _, r := range append([]*annotations.HttpRule{rule}, rule.GetAdditionalBindings()...) {
		method, tmpl := httpPattern(r)
		if method == "" {
			continue
		}
		segs, verb, err := parseTemplate(tmpl)
		if err != nil {
			return fmt.Errorf("%s: %w", md.FullName(), err)
		}
		h.routes = append(h.routes, &route{
			httpMethod: method, segments: segs, verb: verb, body: r.GetBody(),
			input: mt, call: call, name: string(md.FullName()),
		})
	}
	return nil
}

func httpPattern(r *annotations.HttpRule) (method, tmpl string) {
	switch p := r.GetPattern().(type) {
	case *annotations.HttpRule_Get:
		return http.MethodGet, p.Get
	case *annotations.HttpRule_Put:
		return http.MethodPut, p.Put
	case *annotations.HttpRule_Post:
		return http.MethodPost, p.Post
	case *annotations.HttpRule_Delete:
		return http.MethodDelete, p.Delete
	case *annotations.HttpRule_Patch:
		return http.MethodPatch, p.Patch
	case *annotations.HttpRule_Custom:
		return p.Custom.GetKind(), p.Custom.GetPath()
	}
	return "", ""
}

func caller(fn reflect.Value) func(context.Context, proto.Message) (proto.Message, error) {
	return func(ctx context.Context, in proto.Message) (proto.Message, error) {
		out := fn.Call([]reflect.Value{reflect.ValueOf(ctx), reflect.ValueOf(in)})
		if err, _ := out[1].Interface().(error); err != nil {
			return nil, err
		}
		return out[0].Interface().(proto.Message), nil
	}
}

// parseTemplate parses a path template such as
// "/v1/{name=projects/*/topics/*}:publish".
func parseTemplate(tmpl string) ([]segment, string, error) {
	path, verb := tmpl, ""
	if i := strings.LastIndex(tmpl, ":"); i > strings.LastIndex(tmpl, "}") {
		path, verb = tmpl[:i], tmpl[i+1:]
	}
	var segs []segment
	rest := strings.TrimPrefix(path, "/")
	for rest != "" {
		if strings.HasPrefix(rest, "{") {
			end := strings.Index(rest, "}")
			if end < 0 {
				return nil, "", fmt.Errorf("unclosed variable in %q", tmpl)
			}
			field, pattern, ok := strings.Cut(rest[1:end], "=")
			if !ok {
				pattern = "*"
			}
			segs = append(segs, segment{field: field, pattern: strings.Split(pattern, "/")})
			rest = strings.TrimPrefix(rest[end+1:], "/")
			continue
		}
		lit, after, _ := strings.Cut(rest, "/")
		segs = append(segs, segment{literal: lit})
		rest = after
	}
	return segs, verb, nil
}

// match matches unescaped path segments against the template and returns
// the captured variables.
func (rt *route) match(parts []string, verb string) (map[string]string, bool) {
	if verb != rt.verb {
		return nil, false
	}
	vars := map[string]string{}
	i := 0
	for _, s := range rt.segments {
		if s.field == "" {
			if i >= len(parts) || parts[i] != s.literal {
				return nil, false
			}
			i++
			continue
		}
		start := i
		for _, p := range s.pattern {
			switch {
			case i >= len(parts):
				return nil, false
			case p == "**":
				// One or more segments: an empty match would read a
				// collection (.../folders) as a resource name and take the
				// request from the list route.
				i = len(parts)
			case p == "*" || p == parts[i]:
				i++
			default:
				return nil, false
			}
		}
		vars[s.field] = strings.Join(parts[start:i], "/")
	}
	return vars, i == len(parts)
}

// split returns the unescaped path segments of a request and its custom verb.
func split(r *http.Request) (parts []string, verb string, err error) {
	escaped := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	if i := strings.LastIndex(escaped, ":"); i > strings.LastIndex(escaped, "/") {
		escaped, verb = escaped[:i], escaped[i+1:]
	}
	for _, p := range strings.Split(escaped, "/") {
		u, err := url.PathUnescape(p)
		if err != nil {
			return nil, "", status.Errorf(codes.InvalidArgument, "Invalid path segment %q.", p)
		}
		parts = append(parts, u)
	}
	return parts, verb, nil
}

// Match finds the method a request is for and decodes its message, as
// ServeHTTP would before calling it. matched is false when no route fits the
// path and HTTP method. The request's body is read: give Match a copy.
func (h *Handler) Match(r *http.Request) (method string, in proto.Message, matched bool, err error) {
	parts, verb, err := split(r)
	if err != nil {
		return "", nil, false, err
	}
	for _, rt := range h.routes {
		vars, ok := rt.match(parts, verb)
		if !ok || rt.httpMethod != r.Method {
			continue
		}
		in, err := rt.decode(r, vars, h.DecodeBody)
		return rt.name, in, true, err
	}
	return "", nil, false, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts, verb, err := split(r)
	if err != nil {
		WriteError(w, err)
		return
	}

	pathMatched := false
	for _, rt := range h.routes {
		vars, ok := rt.match(parts, verb)
		if !ok {
			continue
		}
		pathMatched = true
		if rt.httpMethod != r.Method {
			continue
		}
		if r.Method == http.MethodPatch {
			r = r.WithContext(context.WithValue(r.Context(), patchBodyKey{}, new(json.RawMessage)))
		}
		in, err := rt.decode(r, vars, h.DecodeBody)
		if err != nil {
			WriteError(w, err)
			return
		}
		if a, ok := r.Context().Value(authorizerKey{}).(Authorizer); ok {
			if err := a.Authorize(r.Context(), rt.name, in); err != nil {
				WriteError(w, err)
				return
			}
		}
		out, err := rt.call(r.Context(), in)
		observe(r.Context(), rt.name, in, out, err)
		if err != nil {
			WriteError(w, err)
			return
		}
		data, err := h.MarshalOptions.Marshal(out)
		if err == nil && h.EncodeBody != nil {
			data, err = h.EncodeBody(data, out)
		}
		if err != nil {
			WriteError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.Write(data)
		return
	}
	if pathMatched {
		WriteError(w, status.Errorf(codes.Unimplemented, "gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path))
		return
	}
	// Unimplemented, not NotFound: Terraform reads a 404 as "the resource is
	// gone", which would hide that the API (schemas, IAM, …) isn't emulated.
	WriteError(w, status.Errorf(codes.Unimplemented, "gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path))
}

// decode builds the request message from the body, path variables and query
// parameters. Path variables win over the same fields in the body.
func (rt *route) decode(r *http.Request, vars map[string]string, decodeBody func([]byte, proto.Message) error) (proto.Message, error) {
	msg := rt.input.New().Interface()
	unmarshal := protojson.UnmarshalOptions{DiscardUnknown: true}

	if rt.body != "" {
		data, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
		if err != nil {
			return nil, err
		}
		if body, ok := r.Context().Value(patchBodyKey{}).(*json.RawMessage); ok {
			*body = data
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			target := msg
			if rt.body != "*" {
				fd := msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(rt.body))
				if fd == nil || fd.Message() == nil {
					return nil, status.Errorf(codes.Internal, "%s: bad body field %q", rt.name, rt.body)
				}
				target = msg.ProtoReflect().Mutable(fd).Message().Interface()
			}
			decode := unmarshal.Unmarshal
			if decodeBody != nil {
				decode = decodeBody
			}
			if data, err = dropNullElements(data, target.ProtoReflect().Descriptor()); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid JSON body: %v.", err)
			}
			if err := decode(data, target); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid JSON body: %v.", err)
			}
		}
	}

	params := map[string][]string{}
	if rt.body != "*" {
		for k, v := range r.URL.Query() {
			if systemParams[k] {
				continue
			}
			params[k] = v
		}
	}
	for k, v := range vars {
		params[k] = []string{v}
	}
	if len(params) == 0 {
		return msg, nil
	}
	fields, err := fieldsJSON(msg.ProtoReflect().Descriptor(), params)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parameters: %v.", err)
	}
	extra := rt.input.New().Interface()
	if err := unmarshal.Unmarshal(fields, extra); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parameters: %v.", err)
	}
	proto.Merge(msg, extra)
	return msg, nil
}

// systemParams are the query parameters every Google API takes, which aren't
// request fields. `fields` (a partial response) is ignored: the whole
// response is sent, which clients accept.
var systemParams = map[string]bool{
	"alt": true, "$alt": true, "prettyPrint": true, "key": true, "fields": true, "$fields": true,
	"quotaUser": true, "userIp": true, "callback": true, "$.xgafv": true, "access_token": true,
	"oauth_token": true, "upload_protocol": true, "uploadType": true, "$userProject": true,
}

// fieldsJSON turns dotted field paths with string values into a JSON object
// protojson can read: {"topic": {"name": "..."}, "pageSize": "10"}.
func fieldsJSON(md protoreflect.MessageDescriptor, params map[string][]string) ([]byte, error) {
	root := map[string]any{}
	for path, values := range params {
		node, desc := root, md
		parts := strings.Split(path, ".")
		for i, p := range parts {
			fd := desc.Fields().ByName(protoreflect.Name(p))
			if fd == nil {
				fd = desc.Fields().ByJSONName(p)
			}
			if fd == nil {
				return nil, fmt.Errorf("unknown parameter %q", path)
			}
			if i < len(parts)-1 {
				if fd.Message() == nil {
					return nil, fmt.Errorf("parameter %q: %s isn't a message", path, p)
				}
				child, _ := node[string(fd.Name())].(map[string]any)
				if child == nil {
					child = map[string]any{}
					node[string(fd.Name())] = child
				}
				node, desc = child, fd.Message()
				continue
			}
			conv := func(s string) (any, error) {
				if fd.Kind() == protoreflect.BoolKind {
					return strconv.ParseBool(s)
				}
				return s, nil
			}
			if fd.IsList() {
				var list []any
				for _, s := range values {
					v, err := conv(s)
					if err != nil {
						return nil, fmt.Errorf("parameter %q: %v", path, err)
					}
					list = append(list, v)
				}
				node[string(fd.Name())] = list
			} else {
				v, err := conv(values[len(values)-1])
				if err != nil {
					return nil, fmt.Errorf("parameter %q: %v", path, err)
				}
				node[string(fd.Name())] = v
			}
		}
	}
	return json.Marshal(root)
}

// httpStatus maps gRPC codes to HTTP statuses, as Google's REST APIs do.
var httpStatus = map[codes.Code]int{
	codes.OK:                 http.StatusOK,
	codes.Canceled:           499,
	codes.Unknown:            http.StatusInternalServerError,
	codes.InvalidArgument:    http.StatusBadRequest,
	codes.DeadlineExceeded:   http.StatusGatewayTimeout,
	codes.NotFound:           http.StatusNotFound,
	codes.AlreadyExists:      http.StatusConflict,
	codes.PermissionDenied:   http.StatusForbidden,
	codes.ResourceExhausted:  http.StatusTooManyRequests,
	codes.FailedPrecondition: http.StatusBadRequest,
	codes.Aborted:            http.StatusConflict,
	codes.OutOfRange:         http.StatusBadRequest,
	codes.Unimplemented:      http.StatusNotImplemented,
	codes.Internal:           http.StatusInternalServerError,
	codes.Unavailable:        http.StatusServiceUnavailable,
	codes.DataLoss:           http.StatusInternalServerError,
	codes.Unauthenticated:    http.StatusUnauthorized,
}

// HTTPError carries a REST-specific status and reason alongside a gRPC status.
type HTTPError struct {
	Status *status.Status
	Code   int
	Reason string
}

func (e *HTTPError) Error() string { return e.Status.Message() }

func (e *HTTPError) GRPCStatus() *status.Status { return e.Status }

// WriteError encodes a gRPC status in Google's REST error envelope.
func WriteError(w http.ResponseWriter, err error) {
	st, _ := status.FromError(err)
	code := httpStatus[st.Code()]
	if code == 0 {
		code = http.StatusInternalServerError
	}
	body := map[string]any{
		"message": st.Message(),
		"status":  rpccode.Code(st.Code()).String(),
	}
	if override, ok := err.(*HTTPError); ok {
		code = override.Code
		body["errors"] = []map[string]string{{
			"domain": "global", "reason": override.Reason, "message": st.Message(),
		}}
	}
	if len(st.Proto().GetDetails()) > 0 {
		var details []json.RawMessage
		for _, detail := range st.Proto().GetDetails() {
			if data, err := protojson.Marshal(detail); err == nil {
				details = append(details, data)
			}
		}
		body["details"] = details
	}
	body["code"] = code
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": body})
}

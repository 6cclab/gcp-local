package lambda

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type route struct {
	method, path, operation string
	status                  int
}

var routes = append([]route{
	{"POST", "/2015-03-31/functions", "CreateFunction", 201},
	{"GET", "/2015-03-31/functions/{FunctionName}", "GetFunction", 200},
	{"GET", "/2020-06-30/functions/{FunctionName}/code-signing-config", "GetFunctionCodeSigningConfig", 200},
	{"GET", "/2015-03-31/functions/{FunctionName}/configuration", "GetFunctionConfiguration", 200},
	{"GET", "/2015-03-31/functions", "ListFunctions", 200},
	{"PUT", "/2015-03-31/functions/{FunctionName}/code", "UpdateFunctionCode", 200},
	{"PUT", "/2015-03-31/functions/{FunctionName}/configuration", "UpdateFunctionConfiguration", 200},
	{"DELETE", "/2015-03-31/functions/{FunctionName}", "DeleteFunction", 204},
	{"POST", "/2015-03-31/functions/{FunctionName}/versions", "PublishVersion", 201},
	{"GET", "/2015-03-31/functions/{FunctionName}/versions", "ListVersionsByFunction", 200},
	{"POST", "/2015-03-31/functions/{FunctionName}/aliases", "CreateAlias", 201},
	{"GET", "/2015-03-31/functions/{FunctionName}/aliases/{Name}", "GetAlias", 200},
	{"PUT", "/2015-03-31/functions/{FunctionName}/aliases/{Name}", "UpdateAlias", 200},
	{"DELETE", "/2015-03-31/functions/{FunctionName}/aliases/{Name}", "DeleteAlias", 204},
	{"GET", "/2015-03-31/functions/{FunctionName}/aliases", "ListAliases", 200},
	{"POST", "/2015-03-31/functions/{FunctionName}/policy", "AddPermission", 201},
	{"DELETE", "/2015-03-31/functions/{FunctionName}/policy/{StatementId}", "RemovePermission", 204},
	{"GET", "/2015-03-31/functions/{FunctionName}/policy", "GetPolicy", 200},
	{"POST", "/2017-03-31/tags/{Resource}", "TagResource", 204},
	{"DELETE", "/2017-03-31/tags/{Resource}", "UntagResource", 204},
	{"GET", "/2017-03-31/tags/{Resource}", "ListTags", 200},
	{"PUT", "/2017-10-31/functions/{FunctionName}/concurrency", "PutFunctionConcurrency", 200},
	{"GET", "/2019-09-30/functions/{FunctionName}/concurrency", "GetFunctionConcurrency", 200},
	{"DELETE", "/2017-10-31/functions/{FunctionName}/concurrency", "DeleteFunctionConcurrency", 204},
	{"GET", "/2016-08-19/account-settings", "GetAccountSettings", 200},
	{"PUT", "/2019-09-25/functions/{FunctionName}/event-invoke-config", "PutFunctionEventInvokeConfig", 200},
	{"GET", "/2019-09-25/functions/{FunctionName}/event-invoke-config", "GetFunctionEventInvokeConfig", 200},
	{"POST", "/2019-09-25/functions/{FunctionName}/event-invoke-config", "UpdateFunctionEventInvokeConfig", 200},
	{"DELETE", "/2019-09-25/functions/{FunctionName}/event-invoke-config", "DeleteFunctionEventInvokeConfig", 204},
	{"POST", "/2015-03-31/event-source-mappings", "CreateEventSourceMapping", 202},
	{"GET", "/2015-03-31/event-source-mappings/{UUID}", "GetEventSourceMapping", 200},
	{"GET", "/2015-03-31/event-source-mappings", "ListEventSourceMappings", 200},
	{"PUT", "/2015-03-31/event-source-mappings/{UUID}", "UpdateEventSourceMapping", 202},
	{"DELETE", "/2015-03-31/event-source-mappings/{UUID}", "DeleteEventSourceMapping", 202},
	{"POST", "/2015-03-31/functions/{FunctionName}/invocations", "Invoke", 200},
	{"POST", "/2021-11-15/functions/{FunctionName}/response-streaming-invocations", "InvokeWithResponseStream", 200},
}, extraRoutes...)

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, route := range routes {
		if route.operation == "GetLayerVersionByArn" {
			continue
		}
		mux.HandleFunc(route.method+" "+route.path, func(w http.ResponseWriter, r *http.Request) {
			s.serve(w, r, route)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/2018-10-31/layers" && r.URL.Query().Get("find") == "LayerVersion" {
			s.serve(w, r, layerByARNRoute)
			return
		}
		_, pattern := mux.Handler(r)
		if pattern == "" {
			writeError(w, missing("Unknown operation: "+r.Method+" "+r.URL.Path))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request, route route) {
	if route.method != r.Method {
		writeError(w, missing("Unknown operation: "+r.Method+" "+r.URL.Path))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 72<<20))
	if err != nil {
		writeError(w, invalid("Could not read request body: %v", err))
		return
	}
	op, _ := s.table.Op(route.operation)
	in := op.NewInput().(*input)
	in.fields = doc{}
	if route.operation == "Invoke" || route.operation == "InvokeWithResponseStream" {
		in.fields["Payload"] = json.RawMessage(body)
		for name, header := range map[string]string{"InvocationType": "Invocation-Type", "LogType": "Log-Type", "ClientContext": "Client-Context"} {
			in.fields[name] = r.Header.Get("X-Amz-" + header)
		}
	} else if len(strings.TrimSpace(string(body))) != 0 {
		if err := json.Unmarshal(body, in); err != nil {
			writeError(w, protocol.Errorf(400, "InvalidRequestContentException", "Could not parse request body."))
			return
		}
	}
	fields := in.fields
	for name, values := range r.URL.Query() {
		switch strings.ToLower(name) {
		case "maxitems":
			value, err := strconv.Atoi(values[0])
			if err != nil || value < 1 {
				writeError(w, invalid("MaxItems must be a positive integer."))
				return
			}
			fields["MaxItems"] = value
		case "tagkeys", "tagkey":
			fields["TagKeys"] = values
		default:
			for _, key := range []string{"Qualifier", "Marker", "FunctionName", "FunctionVersion", "EventSourceArn", "RevisionId", "Arn", "CompatibleArchitecture", "CompatibleRuntime"} {
				if strings.EqualFold(name, key) {
					fields[key] = values[0]
				}
			}
		}
	}
	for _, name := range []string{"FunctionName", "Resource", "Name", "UUID", "StatementId", "LayerName", "VersionNumber"} {
		if value := r.PathValue(name); value != "" {
			if name == "VersionNumber" {
				version, err := strconv.Atoi(value)
				if err != nil || version < 1 {
					writeError(w, invalid("VersionNumber must be a positive integer."))
					return
				}
				fields[name] = version
			} else {
				fields[name] = value
			}
		}
	}
	ctx := r.Context()
	var stream *eventSink
	if route.operation == "InvokeWithResponseStream" {
		// The function's output goes to the client as the function writes it.
		w.Header().Set("X-Amzn-RequestId", protocol.RequestID())
		stream = &eventSink{w: w}
		ctx = withLiveSink(ctx, stream)
	}
	result, err := op.Call(ctx, in)
	if err != nil {
		if stream == nil || !stream.begun {
			writeError(w, err)
		}
		return
	}
	out := result.(*doc)
	if stream != nil {
		if out.integer("StatusCode") == http.StatusNoContent {
			writeInvokeStream(w, *out)
		} else {
			stream.finish(*out)
		}
		return
	}
	w.Header().Set("X-Amzn-RequestId", protocol.RequestID())
	w.Header().Set("Content-Type", "application/json")
	if route.operation == "Invoke" {
		for key, header := range map[string]string{"ExecutedVersion": "Executed-Version", "FunctionError": "Function-Error", "LogResult": "Log-Result"} {
			if value := out.str(key); value != "" {
				w.Header().Set("X-Amz-"+header, value)
			}
		}
		w.WriteHeader(out.integer("StatusCode"))
		if payload, ok := (*out)["Payload"].(json.RawMessage); ok {
			w.Write(payload)
		}
		return
	}
	w.WriteHeader(route.status)
	if route.status != 204 {
		json.NewEncoder(w).Encode(out)
	}
}

func writeError(w http.ResponseWriter, err error) {
	e := protocol.AsError(err)
	kind := "User"
	if e.Status >= 500 {
		kind = "Service"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-RequestId", protocol.RequestID())
	w.Header().Set("X-Amzn-Errortype", e.Code)
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(doc{"Type": kind, "Message": e.Message})
}

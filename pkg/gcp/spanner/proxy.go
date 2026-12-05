package spanner

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/rest"
)

// startWait caps how long a request waits for the emulator to start.
const startWait = 3 * time.Minute

// Handler serves the Spanner port: reading and updating instances, and IAM
// policies (REST), here, and everything else by the emulator: gRPC to its
// gRPC port, REST to its REST port. The HTTP server must accept unencrypted
// HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	// The emulator answers IAM calls with "unimplemented", and can't update
	// instances (instances.go).
	r := &rest.Handler{}
	g := grpc.NewServer()
	instancepb.RegisterInstanceAdminServer(g, &instanceAdmin{s: s})
	longrunningpb.RegisterOperationsServer(g, &operations{s: s})
	admin := instancepb.File_google_spanner_admin_instance_v1_spanner_instance_admin_proto.Services().ByName("InstanceAdmin").Methods()
	opsMethods := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	for _, rule := range []struct {
		md   protoreflect.MethodDescriptor
		http *annotations.HttpRule
		impl any
	}{
		{admin.ByName("GetInstance"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/instances/*}"}}, &instanceAdmin{s: s}},
		{admin.ByName("ListInstances"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{parent=projects/*}/instances"}}, &instanceAdmin{s: s}},
		{admin.ByName("UpdateInstance"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Patch{Patch: "/v1/{instance.name=projects/*/instances/*}"}, Body: "*"}, &instanceAdmin{s: s}},
		{opsMethods.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/instances/*/operations/*}"}}, &operations{s: s}},
	} {
		if err := r.AddRule(rule.md, rule.http, rule.impl); err != nil {
			return nil, err
		}
	}
	iam := iampb.File_google_iam_v1_iam_policy_proto.Services().ByName("IAMPolicy").Methods()
	for _, res := range []string{"projects/*/instances/*", "projects/*/instances/*/databases/*"} {
		for _, m := range []string{"getIamPolicy", "setIamPolicy", "testIamPermissions"} {
			md := iam.ByName(protoreflect.Name(strings.ToUpper(m[:1]) + m[1:]))
			rule := &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v1/{resource=" + res + "}:" + m}, Body: "*"}
			if err := r.AddRule(md, rule, s); err != nil {
				return nil, err
			}
		}
	}

	// gRPC needs HTTP/2; the emulator's REST gateway speaks HTTP/1.1.
	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)
	h1 := &http.Transport{}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			addr := s.restAddr
			if isGRPC(pr.In) {
				addr = s.grpcAddr
			}
			pr.SetURL(&url.URL{Scheme: "http", Host: addr})
			pr.Out.Host = pr.In.Host
		},
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if isGRPC(r) {
				return h2c.RoundTrip(r)
			}
			return h1.RoundTrip(r)
		}),
		ErrorLog:      log.New(io.Discard, "", 0),
		FlushInterval: -1, // stream responses as they come
		// An admin write changes what's recorded. It's saved before the
		// client sees the answer, so a client that stops gcp-local right
		// after the call doesn't lose it.
		ModifyResponse: func(res *http.Response) error {
			gcplocal.GRPCTrailersOnly(res)
			if !isAdminWrite(res.Request) {
				return nil
			}
			ctx, cancel := context.WithTimeout(res.Request.Context(), time.Minute)
			defer cancel()
			projects := []string{requestProject(res.Request)}
			if projects[0] == "" {
				projects, _ = gcplocal.ListProjects(s.stateDir)
			}
			for _, project := range projects {
				if err := s.record(ctx, project); err != nil {
					log.Printf("spanner: couldn't record the instances of %s: %v", project, err)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			fail(w, r, status.Errorf(codes.Unavailable, "The Spanner emulator didn't answer: %v", err))
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), startWait)
		err := s.wait(ctx)
		cancel()
		if err != nil {
			fail(w, req, status.Error(codes.Unavailable, err.Error()))
			return
		}
		switch {
		case isGRPC(req) && localGRPC[req.URL.Path]:
			g.ServeHTTP(w, req)
			return
		case !isGRPC(req) && (isIAMPath(req.URL.Path) || isInstanceCall(req)):
			r.ServeHTTP(w, req)
			return
		}
		// Rows written are saved shortly after: marked when the call starts,
		// and again when it ends, in case a save came in between.
		if db, write := dataWrite(req); write {
			s.writeTo(db)
			defer s.writeTo(db)
		}
		proxy.ServeHTTP(w, req)
	}), nil
}

// localGRPC are the gRPC methods gcp-local serves itself.
var localGRPC = map[string]bool{
	"/google.spanner.admin.instance.v1.InstanceAdmin/GetInstance":    true,
	"/google.spanner.admin.instance.v1.InstanceAdmin/ListInstances":  true,
	"/google.spanner.admin.instance.v1.InstanceAdmin/UpdateInstance": true,
	"/google.longrunning.Operations/GetOperation":                    true,
}

// isInstanceCall reports whether a REST request is one gcp-local serves:
// listing instances, getting or updating one, or getting one of their
// operations.
func isInstanceCall(r *http.Request) bool {
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/")
	if !ok {
		return false
	}
	p := strings.Split(path, "/")
	if len(p) < 3 || p[0] != "projects" || p[2] != "instances" {
		return false
	}
	switch {
	case len(p) == 3:
		return r.Method == http.MethodGet
	case len(p) == 4 && !strings.Contains(p[3], ":"):
		return r.Method == http.MethodGet || r.Method == http.MethodPatch
	case len(p) == 6 && p[4] == "operations":
		return r.Method == http.MethodGet
	}
	return false
}

func isGRPC(r *http.Request) bool {
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// isIAMPath reports whether a REST path is an IAM call on an instance or a
// database: /v1/projects/P/instances/I[/databases/D]:getIamPolicy (or
// setIamPolicy, testIamPermissions).
func isIAMPath(path string) bool {
	name, verb, ok := strings.Cut(strings.TrimPrefix(path, "/v1/"), ":")
	if !ok || !strings.HasPrefix(path, "/v1/") || (verb != "getIamPolicy" && verb != "setIamPolicy" && verb != "testIamPermissions") {
		return false
	}
	p := strings.Split(name, "/")
	return len(p) == 4 && p[0] == "projects" && p[2] == "instances" ||
		len(p) == 6 && p[0] == "projects" && p[2] == "instances" && p[4] == "databases"
}

// isAdminWrite reports whether a request may change instances or databases:
// an instance or database admin call that isn't a read, or REST that isn't
// a GET or a call on a session.
func isAdminWrite(r *http.Request) bool {
	if isGRPC(r) {
		svc, method, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if svc != "google.spanner.admin.instance.v1.InstanceAdmin" && svc != "google.spanner.admin.database.v1.DatabaseAdmin" {
			return false
		}
		return !strings.HasPrefix(method, "Get") && !strings.HasPrefix(method, "List")
	}
	return r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.Contains(r.URL.Path, "/sessions")
}

// requestProject reads the project a request is for: from its REST path, or
// the x-goog-request-params header of a gRPC call. It returns "" when there
// is none.
func requestProject(r *http.Request) string {
	if !isGRPC(r) {
		return projectOf(strings.TrimPrefix(r.URL.Path, "/v1/"))
	}
	for _, kv := range strings.Split(r.Header.Get("x-goog-request-params"), "&") {
		_, v, _ := strings.Cut(kv, "=")
		if v, err := url.QueryUnescape(v); err == nil {
			if p := projectOf(v); p != "" {
				return p
			}
		}
	}
	return ""
}

// projectOf reads P from a name that starts projects/P.
func projectOf(name string) string {
	p := strings.SplitN(name, "/", 3)
	if len(p) < 2 || p[0] != "projects" || gcplocal.ValidateProjectID(p[1]) != nil {
		return ""
	}
	return p[1]
}

// splitName splits a resource name into its parent and its id:
// projects/P/instances/I/databases/D is projects/P/instances/I and D.
func splitName(name string) (parent, id string, ok bool) {
	p := strings.Split(name, "/")
	if len(p) < 4 {
		return "", name, false
	}
	return strings.Join(p[:len(p)-2], "/"), p[len(p)-1], true
}

func lastSegment(name string) string { return name[strings.LastIndex(name, "/")+1:] }

// fail answers in the request's protocol.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	st := status.Convert(err)
	if isGRPC(r) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", strconv.Itoa(int(st.Code())))
		w.Header().Set("Grpc-Message", url.PathEscape(st.Message()))
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": http.StatusServiceUnavailable, "message": st.Message(), "status": "UNAVAILABLE",
	}})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

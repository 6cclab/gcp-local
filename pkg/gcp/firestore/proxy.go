package firestore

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

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// startWait caps how long a request waits for the emulator to start.
const startWait = 3 * time.Minute

// Handler serves the Firestore port: the Admin API (gRPC, and REST under
// /v1/projects/*/databases) here, and everything else (documents, queries,
// listeners, the emulator's own API) by the emulator. The HTTP server must
// accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	adminpb.RegisterFirestoreAdminServer(g, &s.adminServer)
	longrunningpb.RegisterOperationsServer(g, s)

	r := &rest.Handler{}
	if err := r.Register(adminpb.File_google_firestore_admin_v1_firestore_admin_proto.Services().ByName("FirestoreAdmin"), &s.adminServer); err != nil {
		return nil, err
	}
	// Firestore's service config routes operations under the database.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations")
	for method, rule := range map[string]*annotations.HttpRule{
		"GetOperation":   {Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/databases/*/operations/*}"}},
		"ListOperations": {Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/databases/*}/operations"}},
	} {
		if err := r.AddRule(ops.Methods().ByName(protoreflect.Name(method)), rule, s); err != nil {
			return nil, err
		}
	}

	// gRPC needs HTTP/2; the emulator's REST API answers JSON only over
	// HTTP/1.1 (415 over HTTP/2).
	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)
	h1 := &http.Transport{}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: pr.In.Context().Value(addrKey{}).(string)})
			pr.Out.Host = pr.In.Host
			auth := emulatorAuth(pr.In.Header.Get("Authorization"))
			if serviceAccountEmail(s.opts.Tokens, iamcheck.BearerToken(pr.In)) != "" {
				auth = "Bearer owner"
			}
			if auth != "" {
				pr.Out.Header.Set("Authorization", auth)
			}
		},
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			t := h1
			if isGRPC(r) {
				t = h2c
			}
			res, err := t.RoundTrip(r)
			if res != nil {
				res.Request = r
			}
			return res, err
		}),
		// A listener cut short when the emulator stops isn't worth a log
		// line; failed requests go through ErrorHandler.
		ErrorLog:      log.New(io.Discard, "", 0),
		FlushInterval: -1, // stream listener and query responses as they come
		ModifyResponse: func(res *http.Response) error {
			s.recordWriteResult(res)
			gcplocal.GRPCTrailersOnly(res)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			fail(w, r, status.Errorf(codes.Unavailable, "The Firestore emulator didn't answer: %v", err))
		},
	}

	rules := s.RulesHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if project, id, ok := ParseEventPath(req.URL.Path); ok && req.Method == http.MethodPost {
			s.serveEvent(w, req, project, id)
			return
		}
		if isGRPC(req) {
			svc, _, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
			if svc == "google.firestore.admin.v1.FirestoreAdmin" || svc == "google.longrunning.Operations" {
				g.ServeHTTP(w, req)
				return
			}
		} else if isAdminPath(req.URL.Path) {
			r.ServeHTTP(w, req)
			return
		}
		if project, ok := rulesPath(req.URL.Path); ok && req.Method == http.MethodPut {
			s.serveRules(w, req, project)
			return
		}
		if strings.HasPrefix(req.URL.Path, "/firebaserules/") {
			rules.ServeHTTP(w, req)
			return
		}
		queryDB, err := s.checkQuery(req)
		if err != nil {
			fail(w, req, err)
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), startWait)
		addr, err := s.wait(ctx)
		cancel()
		if err != nil {
			fail(w, req, status.Error(codes.Unavailable, err.Error()))
			return
		}
		db, write := requestDatabase(req)
		if queryDB != "" {
			db = queryDB
		}
		if write {
			var writes []documentWrite
			db, writes = requestWrites(req, db)
			finish := s.recordWriteIdentity(req, addr, db, writes)
			defer finish()
		}
		if db != "" {
			s.touch(db, write)
		}
		proxy.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), addrKey{}, addr)))
	}), nil
}

type addrKey struct{}

func isGRPC(r *http.Request) bool {
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// isAdminPath reports whether a REST path is the Admin API's:
// /v1/projects/P/databases[/D[/collectionGroups|operations/...]], but not
// /v1/projects/P/databases/D/documents...
func isAdminPath(path string) bool {
	p := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(p) < 4 || p[0] != "v1" || p[1] != "projects" {
		return false
	}
	if p[3] == "locations" {
		return len(p) >= 6 && (p[5] == "backups" || p[5] == "databases:restore")
	}
	return strings.HasPrefix(p[3], "databases") && (len(p) <= 5 || !strings.HasPrefix(p[5], "documents"))
}

// readMethods are the Firestore calls that don't write.
var readMethods = map[string]bool{
	"GetDocument": true, "ListDocuments": true, "BatchGetDocuments": true, "BeginTransaction": true,
	"Rollback": true, "RunQuery": true, "RunAggregationQuery": true, "PartitionQuery": true,
	"Listen": true, "ListCollectionIds": true, "ExecutePipeline": true,
	"runQuery": true, "batchGet": true, "runAggregationQuery": true, "partitionQuery": true,
	"listen": true, "listCollectionIds": true, "beginTransaction": true, "rollback": true, "executePipeline": true,
}

// requestDatabase reads which database (projects/P/databases/D) a request
// is for, and whether it may write. Client libraries name the database in
// the google-cloud-resource-prefix header; REST paths name it.
func requestDatabase(r *http.Request) (database string, write bool) {
	if isGRPC(r) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		write = !readMethods[method]
		if db := r.Header.Get("google-cloud-resource-prefix"); db != "" {
			return db, write
		}
		for _, kv := range strings.Split(r.Header.Get("x-goog-request-params"), "&") {
			_, v, _ := strings.Cut(kv, "=")
			if v, err := url.QueryUnescape(v); err == nil {
				if db := databaseOf(v); db != "" {
					return db, write
				}
			}
		}
		return "", write
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if strings.HasPrefix(path, "emulator/v1/") {
		path = strings.TrimPrefix(path, "emulator/")
	}
	verb := path[strings.LastIndex(path, ":")+1:]
	write = r.Method != http.MethodGet && !readMethods[verb]
	return databaseOf(strings.TrimPrefix(path, "v1/")), write
}

// databaseOf reads projects/P/databases/D from the start of a name.
func databaseOf(name string) string {
	p := strings.SplitN(name, "/", 5)
	if len(p) < 4 || p[0] != "projects" || p[2] != "databases" {
		return ""
	}
	db, _, _ := strings.Cut(p[3], ":")
	return "projects/" + p[1] + "/databases/" + db
}

// fail answers with an error in the request's protocol.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	st := status.Convert(err)
	if isGRPC(r) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", strconv.Itoa(int(st.Code())))
		w.Header().Set("Grpc-Message", url.PathEscape(st.Message()))
		w.WriteHeader(http.StatusOK)
		return
	}
	code := http.StatusServiceUnavailable
	switch st.Code() {
	case codes.FailedPrecondition, codes.InvalidArgument:
		code = http.StatusBadRequest
	case codes.Internal, codes.Unknown:
		code = http.StatusInternalServerError
	case codes.AlreadyExists:
		code = http.StatusConflict
	case codes.NotFound:
		code = http.StatusNotFound
	case codes.Unimplemented:
		code = http.StatusNotImplemented
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": code, "message": st.Message(), "status": map[codes.Code]string{
			codes.FailedPrecondition: "FAILED_PRECONDITION", codes.InvalidArgument: "INVALID_ARGUMENT",
			codes.Internal: "INTERNAL", codes.Unknown: "UNKNOWN", codes.Unavailable: "UNAVAILABLE",
			codes.AlreadyExists: "ALREADY_EXISTS", codes.NotFound: "NOT_FOUND", codes.Unimplemented: "UNIMPLEMENTED",
		}[st.Code()],
	}})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// emulatorAuth is the Authorization header to send the emulator. It checks
// security rules against a JWT (a Firebase ID token) and against no header
// (a signed-out client); "Bearer owner" is admin access, as server client
// libraries have. Any other token (Terraform's placeholder, gcloud's) gets
// admin access too, rather than an "invalid jwt" error.
func emulatorAuth(header string) string {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if header == "" || ok && strings.Count(token, ".") == 2 {
		return header
	}
	return "Bearer owner"
}

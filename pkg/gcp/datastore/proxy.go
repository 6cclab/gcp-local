package datastore

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gcp-local/pkg/gcp/gcplocal"
)

// startWait caps how long a request waits for the emulator to start.
const startWait = 3 * time.Minute

type addrKey struct{}

// Handler serves the Datastore port: every request goes to the emulator,
// which starts with the first one. The HTTP server must accept unencrypted
// HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	// gRPC needs HTTP/2; the emulator's REST API answers JSON only over
	// HTTP/1.1 (415 over HTTP/2).
	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)
	h1 := &http.Transport{}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: pr.In.Context().Value(addrKey{}).(string)})
			pr.Out.Host = pr.In.Host
		},
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if isGRPC(r) {
				return h2c.RoundTrip(r)
			}
			return h1.RoundTrip(r)
		}),
		ErrorLog:      log.New(io.Discard, "", 0),
		FlushInterval: -1,
		ModifyResponse: func(res *http.Response) error {
			gcplocal.GRPCTrailersOnly(res)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			fail(w, r, status.Errorf(codes.Unavailable, "The Datastore emulator didn't answer: %v", err))
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), startWait)
		addr, err := s.wait(ctx)
		cancel()
		if err != nil {
			fail(w, req, status.Error(codes.Unavailable, err.Error()))
			return
		}
		if project, write := requestProject(req); project != "" && write {
			s.touch(project)
		}
		proxy.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), addrKey{}, addr)))
	}), nil
}

func isGRPC(r *http.Request) bool {
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// readMethods are the Datastore calls that don't write.
var readMethods = map[string]bool{
	"Lookup": true, "RunQuery": true, "RunAggregationQuery": true, "BeginTransaction": true, "Rollback": true,
	"lookup": true, "runQuery": true, "runAggregationQuery": true, "beginTransaction": true, "rollback": true,
}

// requestProject reads which project a request is for, and whether it may
// write. Client libraries name the project in the google-cloud-resource-prefix
// header; REST paths name it (/v1/projects/P:commit).
func requestProject(r *http.Request) (project string, write bool) {
	if isGRPC(r) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		write = !readMethods[method]
		if p := projectOf(r.Header.Get("google-cloud-resource-prefix")); p != "" {
			return p, write
		}
		for _, kv := range strings.Split(r.Header.Get("x-goog-request-params"), "&") {
			if k, v, _ := strings.Cut(kv, "="); k == "project_id" {
				if v, err := url.QueryUnescape(v); err == nil {
					return v, write
				}
			}
		}
		return "", write
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	verb := path[strings.LastIndex(path, ":")+1:]
	write = r.Method != http.MethodGet && !readMethods[verb]
	return projectOf(strings.TrimPrefix(path, "v1/")), write
}

// projectOf reads P from the start of projects/P[...].
func projectOf(name string) string {
	rest, ok := strings.CutPrefix(name, "projects/")
	if !ok {
		return ""
	}
	p, _, _ := strings.Cut(rest, "/")
	p, _, _ = strings.Cut(p, ":")
	return p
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
	http.Error(w, st.Message(), http.StatusServiceUnavailable)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ---- Console ----

// Emulator states, for the console.
const (
	StateNotStarted = "not started"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateFailed     = "failed"
)

// Summary is a project's Datastore as the console shows it.
type Summary struct {
	State string   // one of the State constants
	Error string   // why it failed
	Kinds []string // the project's kinds, while the emulator runs
}

// Summary reports the emulator's state and a project's kinds.
func (s *Service) Summary(ctx context.Context, project string) (Summary, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return Summary{}, err
	}
	var sum Summary
	select {
	case <-s.ready:
		if s.startErr != nil {
			sum.State, sum.Error = StateFailed, s.startErr.Error()
		} else {
			sum.State = StateRunning
			sum.Kinds = s.kinds(ctx, project)
		}
	default:
		sum.State = StateNotStarted
		if s.requested.Load() {
			sum.State = StateStarting
		}
	}
	return sum, nil
}

// kinds lists a project's kinds with the emulator's __kind__ query.
func (s *Service) kinds(ctx context.Context, project string) []string {
	body := `{"partitionId":{"projectId":"` + project + `"},"query":{"kind":[{"name":"__kind__"}]}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+s.addr+"/v1/projects/"+project+":runQuery", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	var out struct {
		Batch struct {
			EntityResults []struct {
				Entity struct {
					Key struct {
						Path []struct{ Name string }
					}
				}
			}
		}
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil {
		return nil
	}
	var kinds []string
	for _, e := range out.Batch.EntityResults {
		if p := e.Entity.Key.Path; len(p) == 1 && !strings.HasPrefix(p[0].Name, "__") {
			kinds = append(kinds, p[0].Name)
		}
	}
	sort.Strings(kinds)
	return kinds
}

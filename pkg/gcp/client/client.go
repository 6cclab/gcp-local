// Package client points Google Cloud's Go client libraries at a running
// gcp-local.
//
//	ep, err := client.SetEndpoints("my-project")
//	if err != nil { ... }
//	// Cloud Storage and Pub/Sub find gcp-local through the environment:
//	gcs, _ := storage.NewClient(ctx)
//	ps, _ := pubsub.NewClient(ctx, "my-project")
//	// The others take options:
//	sm, _ := secretmanager.NewClient(ctx, ep.GRPC("secretmanager")...)
//	fns, _ := functions.NewFunctionRESTClient(ctx, ep.REST("functions")...)
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// Endpoints are the running gcp-local's services.
type Endpoints struct {
	Project string
	urls    map[string]string // service → http://host:port
}

var errNotRunning = errors.New("gcp-local isn't running. Start it with `stackyard gcp start`")

// SetEndpoints finds the running gcp-local (started by `stackyard gcp start`
// with the same GCP_LOCAL_HOME) and sets, in this process, the variables
// the Cloud Storage and Pub/Sub libraries read to find an emulator, plus
// GOOGLE_CLOUD_PROJECT. Clients created afterwards use gcp-local. For the
// other services, pass GRPC or REST options to the client constructor.
func SetEndpoints(project string) (*Endpoints, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, err
	}
	rs, err := gcplocal.ReadRunState()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", gcplocal.RunStatePath(), err)
	}
	if rs == nil || !answers(rs) {
		return nil, errNotRunning
	}
	// Never set a variable that sends a client anywhere but this machine.
	if err := gcplocal.CheckLocal(rs); err != nil {
		return nil, err
	}
	ep := &Endpoints{Project: project, urls: map[string]string{}}
	for _, s := range rs.Services {
		ep.urls[s.Name] = s.URL
		if variable, value, ok := gcplocal.EmulatorHost(s.Name, s.URL); ok {
			os.Setenv(variable, value)
		}
	}
	os.Setenv("GOOGLE_CLOUD_PROJECT", project)
	return ep, nil
}

// answers reports whether a service of the recorded gcp-local answers its
// health check with the recorded pid: the run state isn't left over from a
// gcp-local that's gone.
func answers(rs *local.RunState) bool {
	c := &http.Client{Timeout: time.Second}
	for _, s := range rs.Services {
		res, err := c.Get(s.URL + gcplocal.HealthPath)
		if err != nil {
			continue
		}
		var h local.Health
		ok := res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&h) == nil && h.PID == rs.PID
		res.Body.Close()
		if ok {
			return true
		}
	}
	return false
}

// URL is a service's base URL ("http://localhost:9005"), or "" if it isn't
// running.
func (ep *Endpoints) URL(service string) string { return ep.urls[service] }

// GRPC returns the options for a gRPC client (secretmanager.NewClient,
// admin.NewIamClient, functions.NewFunctionClient): gcp-local's address,
// no TLS and no credentials.
func (ep *Endpoints) GRPC(service string) []option.ClientOption {
	return []option.ClientOption{
		option.WithEndpoint(strings.TrimPrefix(ep.urlOrMissing(service), "http://")),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}

// REST returns the options for a REST client (secretmanager.NewRESTClient,
// functions.NewFunctionRESTClient, bigquery.NewClient): gcp-local's URL
// and no credentials.
func (ep *Endpoints) REST(service string) []option.ClientOption {
	u := ep.urlOrMissing(service)
	switch service {
	case "bigquery":
		u += "/bigquery/v2/" // the Go client wants the API's path, and doesn't read BIGQUERY_EMULATOR_HOST
	case "storage":
		u += "/storage/v1/" // as for BigQuery; STORAGE_EMULATOR_HOST works without it
	}
	return []option.ClientOption{option.WithEndpoint(u), option.WithoutAuthentication()}
}

// GRPCAs is GRPC with every call made as a principal, for when IAM is
// enforced. token is what goes after "Bearer ": "gcp-local:user:EMAIL",
// "gcp-local:serviceAccount:EMAIL", "gcp-local:admin", or a token
// gcp-local issued.
func (ep *Endpoints) GRPCAs(service, token string) []option.ClientOption {
	return append(ep.GRPC(service), option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearer(token))))
}

// RESTAs is REST with every call made as a principal (see GRPCAs).
func (ep *Endpoints) RESTAs(service, token string) []option.ClientOption {
	opts := ep.REST(service)
	return append(opts[:1], option.WithHTTPClient(&http.Client{Transport: bearer(token)}))
}

// bearer sends a token on gRPC calls and HTTP requests. gcp-local serves
// plain HTTP, so it doesn't ask for TLS.
type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}

func (bearer) RequireTransportSecurity() bool { return false }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// urlOrMissing returns a placeholder for a service that isn't running, so a
// client fails on its first call with an address that says why.
func (ep *Endpoints) urlOrMissing(service string) string {
	if u := ep.urls[service]; u != "" {
		return u
	}
	return "http://gcp-local-is-not-running-" + service + ".invalid"
}

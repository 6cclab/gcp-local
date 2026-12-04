// Package client points Google Cloud's Go client libraries at a running
// local-stack.
//
//	ep, err := client.SetEndpoints("my-project")
//	if err != nil { ... }
//	// Cloud Storage and Pub/Sub find local-stack through the environment:
//	gcs, _ := storage.NewClient(ctx)
//	ps, _ := pubsub.NewClient(ctx, "my-project")
//	// The others take options:
//	sm, _ := secretmanager.NewClient(ctx, ep.GRPC("secretmanager")...)
//	fns, _ := functions.NewFunctionRESTClient(ctx, ep.REST("functions")...)
package client

import (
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

	"local-stack/pkg/localstack"
)

// Endpoints are the running local-stack's services.
type Endpoints struct {
	Project string
	urls    map[string]string // service → http://host:port
}

var errNotRunning = errors.New("local-stack isn't running. Start it with `local-stack start`")

// SetEndpoints finds the running local-stack (started by `local-stack start`
// with the same LOCAL_STACK_HOME) and sets, in this process, the variables
// the Cloud Storage and Pub/Sub libraries read to find an emulator, plus
// GOOGLE_CLOUD_PROJECT. Clients created afterwards use local-stack. For the
// other services, pass GRPC or REST options to the client constructor.
func SetEndpoints(project string) (*Endpoints, error) {
	if err := localstack.ValidateProjectID(project); err != nil {
		return nil, err
	}
	rs, err := localstack.ReadRunState()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", localstack.RunStatePath(), err)
	}
	if rs == nil || !answers(rs) {
		return nil, errNotRunning
	}
	// Never set a variable that sends a client anywhere but this machine.
	if err := rs.CheckLocal(); err != nil {
		return nil, err
	}
	ep := &Endpoints{Project: project, urls: map[string]string{}}
	for _, s := range rs.Services {
		ep.urls[s.Name] = s.URL
		if variable, value, ok := localstack.EmulatorHost(s.Name, s.URL); ok {
			os.Setenv(variable, value)
		}
	}
	os.Setenv("GOOGLE_CLOUD_PROJECT", project)
	return ep, nil
}

// answers reports whether a service of the recorded local-stack answers its
// health check with the recorded pid: the run state isn't left over from a
// local-stack that's gone.
func answers(rs *localstack.RunState) bool {
	c := &http.Client{Timeout: time.Second}
	for _, s := range rs.Services {
		res, err := c.Get(s.URL + localstack.HealthPath)
		if err != nil {
			continue
		}
		var h localstack.Health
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
// admin.NewIamClient, functions.NewFunctionClient): local-stack's address,
// no TLS and no credentials.
func (ep *Endpoints) GRPC(service string) []option.ClientOption {
	return []option.ClientOption{
		option.WithEndpoint(strings.TrimPrefix(ep.urlOrMissing(service), "http://")),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}

// REST returns the options for a REST client (secretmanager.NewRESTClient,
// functions.NewFunctionRESTClient, bigquery.NewClient): local-stack's URL
// and no credentials.
func (ep *Endpoints) REST(service string) []option.ClientOption {
	u := ep.urlOrMissing(service)
	if service == "bigquery" {
		u += "/bigquery/v2/" // the Go client wants the API's path, and doesn't read BIGQUERY_EMULATOR_HOST
	}
	return []option.ClientOption{option.WithEndpoint(u), option.WithoutAuthentication()}
}

// urlOrMissing returns a placeholder for a service that isn't running, so a
// client fails on its first call with an address that says why.
func (ep *Endpoints) urlOrMissing(service string) string {
	if u := ep.urls[service]; u != "" {
		return u
	}
	return "http://local-stack-is-not-running-" + service + ".invalid"
}

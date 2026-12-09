// Package awstest runs aws-local services in-process for tests, behind a
// real edge, and gives AWS SDK clients pointed at it.
package awstest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/edge"
)

// Stack is an edge on an httptest server.
type Stack struct {
	URL      string
	StateDir string
	Edge     *edge.Edge
	Creds    *awslocal.Credentials
}

// New starts an empty edge with its own state directory. Register services
// on s.Edge before making calls.
func New(t testing.TB) *Stack {
	t.Helper()
	dir := t.TempDir()
	creds, err := awslocal.OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { creds.Close() })
	e := edge.New(creds, awslocal.DefaultRegion)
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return &Stack{URL: srv.URL, StateDir: dir, Edge: e, Creds: creds}
}

// Config is an SDK config for the stack with access key "test", as most
// LocalStack-era configs use.
func (s *Stack) Config() aws.Config { return s.ConfigAs("test", "test", "") }

// ConfigAs is an SDK config signing with the given credentials.
func (s *Stack) ConfigAs(key, secret, token string) aws.Config {
	return aws.Config{
		Region:       awslocal.DefaultRegion,
		Credentials:  credentials.NewStaticCredentialsProvider(key, secret, token),
		BaseEndpoint: aws.String(s.URL),
		HTTPClient:   http.DefaultClient,
	}
}

package gcp

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/cloud/audit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
)

// The daemon-side pull host names an address the Docker daemon can reach
// (#112): a VM-backed daemon (Colima) has no registry at its own localhost,
// so the default is host.docker.internal; an override may supply its own
// host, or a full host:port that wins over the registry's port.
func TestRegistryPullHost(t *testing.T) {
	for name, c := range map[string]struct{ override, want string }{
		"VM-backed daemon by default": {"", "host.docker.internal:11013"},
		"blank override is the default": {"  ", "host.docker.internal:11013"},
		"host override takes the registry port": {"host.lima.internal", "host.lima.internal:11013"},
		"host:port override wins": {"localhost:9999", "localhost:9999"},
		"ipv6 override": {"[::1]", "[::1]:11013"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := registryPullHost("11013", c.override); got != c.want {
				t.Fatalf("registryPullHost = %q, want %q", got, c.want)
			}
		})
	}
}

type cleanupAuditRecorder struct{ entries []*loggingpb.LogEntry }

func (r *cleanupAuditRecorder) Write(entries ...*loggingpb.LogEntry) {
	r.entries = append(r.entries, entries...)
}

func TestArtifactRegistryConnections(t *testing.T) {
	const project = "my-project"
	const parent = "projects/" + project
	const location = parent + "/locations/us-central1"
	const repo = location + "/repositories/files"
	const reader = "user:reader@example.com"
	dir := t.TempDir()
	ctx := t.Context()
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: iamcheck.NewTokens(nil, nil)})
	defer guard.Close()
	e := &enforcement{on: true, guard: guard}

	secrets, err := secretmanager.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer secrets.Close()
	secret, err := secrets.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent: parent, SecretId: "upstream", Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	version, err := secrets.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent: secret.GetName(), Payload: &secretmanagerpb.SecretPayload{Data: []byte("password")},
	})
	if err != nil {
		t.Fatal(err)
	}
	var logs cleanupAuditRecorder
	c := registryConnections(e, nil, secrets, &logs)
	agent := "serviceAccount:service-" + gcplocal.ProjectNumber(project) + "@gcp-sa-artifactregistry.iam.gserviceaccount.com"
	if _, err := c.Secret(ctx, agent, version.GetName()); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("secret access without grant: %v", err)
	}
	if _, err := secrets.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{
		Resource: secret.GetName(), Policy: &iampb.Policy{Bindings: []*iampb.Binding{{
			Role: "roles/secretmanager.secretAccessor", Members: []string{agent},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	if password, err := c.Secret(ctx, agent, version.GetName()); err != nil || string(password) != "password" {
		t.Fatalf("secret read with grant: %v", err)
	}

	registry, err := artifactregistry.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetConnections(c)
	if _, err := registry.CreateRepository(ctx, &artifactregistrypb.CreateRepositoryRequest{
		Parent: location, RepositoryId: "files", Repository: &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_GENERIC},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{
		Resource: repo, Policy: &iampb.Policy{Bindings: []*iampb.Binding{{
			Role: "roles/artifactregistry.reader", Members: []string{reader},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	handler, err := registry.Handler()
	if err != nil {
		t.Fatal(err)
	}
	upload := "/upload/v1/" + repo + "/genericArtifacts:create?packageId=pkg&versionId=v1&filename=file"
	download := "/download/v1/" + repo + "/files/pkg:v1:file:download"
	for _, tc := range []struct {
		method, path, caller string
		want                 int
	}{
		{"POST", upload, "", http.StatusUnauthorized},
		{"POST", upload, "gcp-local:" + reader, http.StatusForbidden},
		{"POST", upload, "gcp-local:admin", http.StatusOK},
		{"GET", download, "", http.StatusUnauthorized},
		{"GET", download, "gcp-local:user:other@example.com", http.StatusForbidden},
		{"GET", download, "gcp-local:" + reader, http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.caller != "" {
			req.Header.Set("Authorization", "Bearer "+tc.caller)
		}
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		if reply.Code != tc.want {
			t.Fatalf("%s as %s: %d, want %d: %s", tc.method, tc.caller, reply.Code, tc.want, reply.Body)
		}
	}

	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/v2/", nil))
	if reply.Code != http.StatusUnauthorized || reply.Header().Get("WWW-Authenticate") != `Basic realm="gcp-local"` {
		t.Fatalf("Docker auth challenge: %d, %v", reply.Code, reply.Header())
	}
	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.SetBasicAuth("oauth2accesstoken", "gcp-local:"+reader)
	reply = httptest.NewRecorder()
	handler.ServeHTTP(reply, req)
	if reply.Code != http.StatusOK {
		t.Fatalf("Docker auth with token: %d, %s", reply.Code, reply.Body)
	}

	c.CleanupAudit([]artifactregistry.CleanupEvent{{Time: time.Unix(1000, 0), Version: repo + "/packages/pkg/versions/v1", DryRun: true}})
	var entry audit.AuditLog
	if len(logs.entries) != 1 || logs.entries[0].GetProtoPayload().UnmarshalTo(&entry) != nil ||
		entry.GetRequest().GetFields()["parent"].GetStringValue() != repo+"/packages/-" ||
		!entry.GetRequest().GetFields()["validateOnly"].GetBoolValue() ||
		entry.GetRequest().GetFields()["names"].GetListValue().GetValues()[0].GetStringValue() != repo+"/packages/pkg/versions/v1" {
		t.Fatalf("cleanup audit: %v", logs.entries)
	}
}

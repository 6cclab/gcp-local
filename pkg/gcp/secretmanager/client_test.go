package secretmanager

// These tests drive the emulator with the real Go client, over gRPC and over
// REST, against one server, the way gcp-local serves it.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

const parent = "projects/my-project"

type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

type emulator struct {
	svc        *Service
	srv        *httptest.Server
	grpcClient *secretmanager.Client
	restClient *secretmanager.Client
	dir        string
	clock      *stepClock
}

// advance steps the service's clock.
func (e *emulator) advance(d time.Duration) {
	e.clock.mu.Lock()
	defer e.clock.mu.Unlock()
	e.clock.t = e.clock.t.Add(d)
}

func startEmulator(t *testing.T, dir string) *emulator {
	t.Helper()
	clock := &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	svc, err := Open(dir, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	ctx := context.Background()
	gc, err := secretmanager.NewClient(ctx,
		option.WithEndpoint(srv.Listener.Addr().String()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := secretmanager.NewRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	e := &emulator{svc: svc, srv: srv, grpcClient: gc, restClient: rc, dir: dir, clock: clock}
	t.Cleanup(func() {
		gc.Close()
		rc.Close()
		srv.Close()
		svc.Close()
	})
	return e
}

// code reads the gRPC code of an error from either transport: REST errors
// carry it as the status field of the JSON error body.
func code(err error) codes.Code {
	var herr *googleapi.Error
	if errors.As(err, &herr) {
		var body struct{ Error struct{ Status string } }
		json.Unmarshal([]byte(herr.Body), &body)
		for c := codes.OK; c <= codes.Unauthenticated; c++ {
			if rpccode.Code(c).String() == body.Error.Status {
				return c
			}
		}
		return codes.Unknown
	}
	return status.Code(err)
}

func automatic() *secretmanagerpb.Replication {
	return &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}
}

// Both transports: the client library (gRPC) and REST (what Terraform uses).
func clients(t *testing.T, e *emulator) map[string]*secretmanager.Client {
	return map[string]*secretmanager.Client{"grpc": e.grpcClient, "rest": e.restClient}
}

func TestSecretLifecycle(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	for transport, c := range clients(t, e) {
		t.Run(transport, func(t *testing.T) {
			id := "db-password-" + transport
			sec, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
				Parent: parent, SecretId: id,
				Secret: &secretmanagerpb.Secret{Replication: automatic(), Labels: map[string]string{"env": "dev"},
					Expiration: &secretmanagerpb.Secret_Ttl{Ttl: durationpb.New(time.Hour)}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if sec.Name != parent+"/secrets/"+id || sec.Etag == "" || sec.GetExpireTime().AsTime() != time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC) {
				t.Errorf("created %v", sec)
			}
			if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id, Secret: &secretmanagerpb.Secret{Replication: automatic()}}); code(err) != codes.AlreadyExists {
				t.Errorf("duplicate: %v", err)
			}

			for _, v := range []string{"one", "two"} {
				if _, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte(v)}}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: sec.Name + "/versions/latest"})
			if err != nil || string(got.Payload.Data) != "two" || got.Name != sec.Name+"/versions/2" || got.Payload.GetDataCrc32C() != crc32c([]byte("two")) {
				t.Fatalf("access latest: %v %v", got, err)
			}

			// Disabled versions can't be read; destroyed ones lose their value for good.
			if _, err := c.DisableSecretVersion(ctx, &secretmanagerpb.DisableSecretVersionRequest{Name: sec.Name + "/versions/2"}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: sec.Name + "/versions/2"}); code(err) != codes.FailedPrecondition {
				t.Errorf("access disabled: %v", err)
			}
			c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{Name: sec.Name + "/versions/2"})
			if _, err := c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: sec.Name + "/versions/1"}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{Name: sec.Name + "/versions/1"}); code(err) != codes.FailedPrecondition {
				t.Errorf("enable destroyed: %v", err)
			}

			var states []string
			it := c.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{Parent: sec.Name, PageSize: 1})
			for {
				v, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				states = append(states, v.State.String())
			}
			if len(states) != 2 || states[0] != "ENABLED" || states[1] != "DESTROYED" {
				t.Errorf("versions, newest first: %v", states)
			}

			// Aliases and update masks.
			upd, err := c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{
				Secret:     &secretmanagerpb.Secret{Name: sec.Name, VersionAliases: map[string]int64{"current": 2}, Labels: map[string]string{"env": "prod"}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"version_aliases", "labels"}},
			})
			if err != nil || upd.Labels["env"] != "prod" || upd.Etag == sec.Etag {
				t.Fatalf("update: %v %v", upd, err)
			}
			if got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: sec.Name + "/versions/current"}); err != nil || string(got.Payload.Data) != "two" {
				t.Errorf("access by alias: %v %v", got, err)
			}
			if _, err := c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{
				Secret: &secretmanagerpb.Secret{Name: sec.Name, Etag: sec.Etag, Labels: map[string]string{}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
			}); code(err) != codes.Aborted {
				t.Errorf("stale etag: %v", err)
			}

			if err := c.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: sec.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: sec.Name}); code(err) != codes.NotFound {
				t.Errorf("after delete: %v", err)
			}
		})
	}
}

func TestPayloadChecksAndValidation(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	c := e.grpcClient
	sec, _ := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "api-key", Secret: &secretmanagerpb.Secret{Replication: automatic()}})
	wrong := crc32c([]byte("abc")) + 1
	if _, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("abc"), DataCrc32C: &wrong}}); code(err) != codes.InvalidArgument {
		t.Errorf("checksum mismatch: %v", err)
	}
	if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "no-replication", Secret: &secretmanagerpb.Secret{}}); code(err) != codes.InvalidArgument {
		t.Errorf("no replication: %v", err)
	}
	if _, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: sec.Name + "/versions/latest"}); code(err) != codes.NotFound {
		t.Errorf("latest of an empty secret: %v", err)
	}
	if _, err := c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{
		Secret: &secretmanagerpb.Secret{Name: sec.Name, VersionAliases: map[string]int64{"x": 9}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"version_aliases"}},
	}); code(err) != codes.InvalidArgument {
		t.Errorf("alias to a missing version: %v", err)
	}
}

func TestSecretIAM(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	c := e.restClient
	sec, _ := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "shared", Secret: &secretmanagerpb.Secret{Replication: automatic()}})
	p, err := c.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: sec.Name})
	if err != nil {
		t.Fatal(err)
	}
	p.Bindings = []*iampb.Binding{{Role: "roles/secretmanager.secretAccessor", Members: []string{"serviceAccount:app@my-project.iam.gserviceaccount.com"}}}
	if _, err := c.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: sec.Name, Policy: p}); err != nil {
		t.Fatal(err)
	}
	got, err := e.grpcClient.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: sec.Name})
	if err != nil || len(got.Bindings) != 1 {
		t.Errorf("policy over gRPC: %v %v", got, err)
	}
	if _, err := c.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: parent + "/secrets/missing"}); code(err) != codes.NotFound {
		t.Errorf("missing secret: %v", err)
	}
}

// Values are encrypted at rest and survive a restart (same key file).
func TestEncryptedAtRestAndRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e := startEmulator(t, dir)
	sec, _ := e.grpcClient.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "token", Secret: &secretmanagerpb.Secret{Replication: automatic()}})
	value := []byte("correct-horse-battery-staple")
	if _, err := e.grpcClient.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: value}}); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open(local.SQLiteDriver, filepath.Join(gcplocal.ProjectDir(dir, "my-project"), gcplocal.ProjectDBFile))
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	if err := db.QueryRow(`SELECT payload FROM sm_versions`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if len(stored) == 0 || bytes.Contains(stored, value) {
		t.Fatalf("stored payload isn't encrypted: %q", stored)
	}

	e2 := startEmulator(t, dir)
	got, err := e2.grpcClient.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: sec.Name + "/versions/1"})
	if err != nil || !bytes.Equal(got.Payload.Data, value) {
		t.Errorf("after restart: %v %v", got, err)
	}
}

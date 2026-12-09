package redis

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	redisapi "cloud.google.com/go/redis/apiv1"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/genproto/googleapis/type/timeofday"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerTLSReplicasFailoverAndRDBTransfer(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dir := t.TempDir()
	clock := time.Now().UTC()
	maintenanceDay := dayofweek.DayOfWeek((int(clock.Weekday())+1)%7 + 1)
	objects, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer objects.Close()
	if err := objects.EnsureBucket("my-project", "redis-backups", "EU"); err != nil {
		t.Fatal(err)
	}
	svc, err := Open(dir, Options{Runtime: &containers.Docker{}, AnyPort: true, Storage: objects, Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	handler, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := redisapi.NewCloudRedisRESTClient(ctx, option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	create := func(t *testing.T, id string, spec *redispb.Instance) *redispb.Instance {
		t.Helper()
		op, err := client.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: id, Instance: spec})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := op.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}
	ha := create(t, "secure", &redispb.Instance{
		Tier: redispb.Instance_STANDARD_HA, MemorySizeGb: 1, AuthEnabled: true,
		TransitEncryptionMode: redispb.Instance_SERVER_AUTHENTICATION,
		ReadReplicasMode:      redispb.Instance_READ_REPLICAS_ENABLED, ReplicaCount: 2,
		MaintenancePolicy: &redispb.MaintenancePolicy{WeeklyMaintenanceWindow: []*redispb.WeeklyMaintenanceWindow{{
			Day: maintenanceDay, StartTime: &timeofday.TimeOfDay{Hours: 3},
		}}},
	})
	if len(ha.ServerCaCerts) != 1 || ha.ServerCaCerts[0].Sha1Fingerprint == "" || len(ha.Nodes) != 3 || ha.MaintenanceSchedule == nil {
		t.Fatalf("missing CA, nodes, or maintenance schedule: %v", ha)
	}
	auth, err := client.GetInstanceAuthString(ctx, &redispb.GetInstanceAuthStringRequest{Name: ha.Name})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ha.ServerCaCerts[0].Cert)) {
		t.Fatal("invalid server CA")
	}
	secure := RESP{TLSConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	primary := net.JoinHostPort(ha.Host, strconv.Itoa(int(ha.Port)))
	read := net.JoinHostPort(ha.ReadEndpoint, strconv.Itoa(int(ha.ReadEndpointPort)))
	require := func(t *testing.T, redis RESP, addr, password, want string, args ...string) {
		t.Helper()
		if got, err := redis.Do(ctx, addr, password, args...); err != nil || got != want {
			t.Fatalf("%v at %s = %q, %v; want %q", args, addr, got, err, want)
		}
	}
	t.Run("verified TLS", func(t *testing.T) {
		require(t, secure, primary, auth.AuthString, "OK", "SET", "session", "active")
		if _, err := (RESP{}).Do(ctx, primary, auth.AuthString, "PING"); err == nil {
			t.Fatal("plaintext connection succeeded")
		}
	})
	t.Run("read replicas", func(t *testing.T) {
		require(t, secure, primary, auth.AuthString, "2", "WAIT", "2", "5000")
		for i := 0; i < 2; i++ {
			require(t, secure, read, auth.AuthString, "active", "GET", "session")
		}
		if _, err := secure.Do(ctx, read, auth.AuthString, "SET", "session", "wrong"); err == nil {
			t.Fatal("the read endpoint accepted a write")
		}
	})
	t.Run("failover", func(t *testing.T) {
		op, err := client.FailoverInstance(ctx, &redispb.FailoverInstanceRequest{Name: ha.Name})
		if err != nil {
			t.Fatal(err)
		}
		got, err := op.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.Port != ha.Port || got.CurrentLocationId != ha.AlternativeLocationId || got.Nodes[0].Id == ha.Nodes[0].Id {
			t.Fatalf("primary did not move behind the stable endpoint: %v", got)
		}
		require(t, secure, primary, auth.AuthString, "active", "GET", "session")
		require(t, secure, primary, auth.AuthString, "OK", "SET", "after-failover", "yes")
	})
	t.Run("export and import", func(t *testing.T) {
		const uri = "gs://redis-backups/exports/dump.rdb"
		export, err := client.ExportInstance(ctx, &redispb.ExportInstanceRequest{Name: ha.Name,
			OutputConfig: &redispb.OutputConfig{Destination: &redispb.OutputConfig_GcsDestination{GcsDestination: &redispb.GcsDestination{Uri: uri}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := export.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		dst := create(t, "restore", &redispb.Instance{MemorySizeGb: 1})
		addr := net.JoinHostPort(dst.Host, strconv.Itoa(int(dst.Port)))
		require(t, RESP{}, addr, "", "OK", "SET", "old", "remove")
		load, err := client.ImportInstance(ctx, &redispb.ImportInstanceRequest{Name: dst.Name,
			InputConfig: &redispb.InputConfig{Source: &redispb.InputConfig_GcsSource{GcsSource: &redispb.GcsSource{Uri: uri}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := load.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		if got, _ := (RESP{}).Do(ctx, addr, "", "GET", "session"); got != "active" {
			rc, _, err := objects.ReadObject("redis-backups", "exports/dump.rdb", 0)
			var dump []byte
			if err == nil {
				dump, _ = io.ReadAll(rc)
				rc.Close()
			}
			info, infoErr := (RESP{}).Do(ctx, addr, "", "INFO", "server")
			keys, _ := (RESP{}).Do(ctx, addr, "", "KEYS", "*")
			t.Logf("import did not restore the export: export %d bytes, has session=%v has after-failover=%v; restore keys %q; server %v %q", len(dump), bytes.Contains(dump, []byte("session")), bytes.Contains(dump, []byte("after-failover")), keys, infoErr, info)
		}
		require(t, RESP{}, addr, "", "active", "GET", "session")
		require(t, RESP{}, addr, "", "yes", "GET", "after-failover")
		require(t, RESP{}, addr, "", "0", "EXISTS", "old")
	})
	// Immediate maintenance must keep the dataset and advance the version.
	t.Run("maintenance", func(t *testing.T) {
		op, err := client.RescheduleMaintenance(ctx, &redispb.RescheduleMaintenanceRequest{Name: ha.Name, RescheduleType: redispb.RescheduleMaintenanceRequest_IMMEDIATE})
		if err != nil {
			t.Fatal(err)
		}
		updated, err := op.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if updated.MaintenanceVersion == ha.MaintenanceVersion {
			t.Fatal("maintenance version did not advance")
		}
		require(t, secure, primary, auth.AuthString, "yes", "GET", "after-failover")
	})
}

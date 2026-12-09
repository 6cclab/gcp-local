package redis

// Against real Redis servers in Docker: runs only with
// STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	redisapi "cloud.google.com/go/redis/apiv1"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

func TestDockerRealServer(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	dir := t.TempDir()
	rt := &containers.Docker{}
	t.Cleanup(func() {
		rt.StopAll(ctx, map[string]string{containers.LabelKind: KindRedis, containers.LabelState: local.StateKey(dir)})
	})

	start := func() (*Service, *redisapi.CloudRedisClient, func()) {
		svc, err := Open(dir, Options{Runtime: rt, AnyPort: true})
		if err != nil {
			t.Fatal(err)
		}
		h, err := svc.Handler()
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(h)
		c, err := redisapi.NewCloudRedisRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		return svc, c, func() { c.Close(); srv.Close(); svc.Close() }
	}
	_, client, stop := start()
	defer func() { stop() }()

	op, err := client.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{
		MemorySizeGb: 1, AuthEnabled: true, RedisVersion: "REDIS_7_0", RedisConfigs: map[string]string{"maxmemory-policy": "allkeys-lru"},
		// With RDB snapshots, as on Memorystore, the data survives a restart.
		PersistenceConfig: &redispb.PersistenceConfig{PersistenceMode: redispb.PersistenceConfig_RDB, RdbSnapshotPeriod: redispb.PersistenceConfig_ONE_HOUR}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err := client.GetInstance(ctx, &redispb.GetInstanceRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	auth, err := client.GetInstanceAuthString(ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))
	do := func(password string, args ...string) (string, error) { return RESP{}.Do(ctx, addr, password, args...) }

	// The server is the one the instance reports, with AUTH and its settings.
	if _, err := do("", "GET", "k"); err == nil || !strings.Contains(err.Error(), "NOAUTH") {
		t.Errorf("a command without AUTH: %v", err)
	}
	if _, err := do("wrong", "GET", "k"); err == nil {
		t.Error("a wrong password was accepted")
	}
	if out, err := do(auth.AuthString, "INFO", "server"); err != nil || !strings.Contains(out, "redis_version:7.0") {
		t.Errorf("version: %q %v", out, err)
	}
	if out, err := do(auth.AuthString, "CONFIG", "GET", "maxmemory-policy"); err != nil || out != "maxmemory-policy allkeys-lru" {
		t.Errorf("policy: %q %v", out, err)
	}
	if out, err := do(auth.AuthString, "CONFIG", "GET", "maxmemory"); err != nil || out != "maxmemory 1073741824" {
		t.Errorf("maxmemory: %q %v", out, err)
	}
	if out, err := do(auth.AuthString, "SET", "greeting", "hello"); err != nil || out != "OK" {
		t.Fatalf("SET: %q %v", out, err)
	}
	if out, err := do(auth.AuthString, "GET", "greeting"); err != nil || out != "hello" {
		t.Fatalf("GET: %q %v", out, err)
	}

	// An update reaches the running server.
	uop, err := client.UpdateInstance(ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"redis_configs", "memory_size_gb"}},
		Instance: &redispb.Instance{Name: cacheName, MemorySizeGb: 2, RedisConfigs: map[string]string{"maxmemory-policy": "noeviction"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if out, _ := do(auth.AuthString, "CONFIG", "GET", "maxmemory-policy"); out != "maxmemory-policy noeviction" {
		t.Errorf("policy after update: %q", out)
	}
	if out, _ := do(auth.AuthString, "CONFIG", "GET", "maxmemory"); out != "maxmemory 2147483648" {
		t.Errorf("maxmemory after update: %q", out)
	}

	// Stopping gcp-local saves and stops the server; starting it again brings the data back.
	stop()
	if _, err := do(auth.AuthString, "PING"); err == nil {
		t.Error("the server kept running after Close")
	}
	_, client, stop = start()
	deadline := time.Now().Add(2 * time.Minute) // backstop
	for {
		got, err := client.GetInstance(ctx, &redispb.GetInstanceRequest{Name: cacheName})
		if err == nil && got.State == redispb.Instance_READY {
			inst = got
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the instance didn't come back: %v %v", got, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	addr = net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))
	if out, err := do(auth.AuthString, "GET", "greeting"); err != nil || out != "hello" {
		t.Errorf("data after restart: %q %v", out, err)
	}
	if out, _ := do(auth.AuthString, "CONFIG", "GET", "maxmemory-policy"); out != "maxmemory-policy noeviction" {
		t.Errorf("policy after restart: %q", out)
	}

	// Upgrading keeps the data.
	gop, err := client.UpgradeInstance(ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_7_2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	inst, _ = client.GetInstance(ctx, &redispb.GetInstanceRequest{Name: cacheName})
	addr = net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))
	if out, err := do(auth.AuthString, "INFO", "server"); err != nil || !strings.Contains(out, "redis_version:7.2") {
		t.Errorf("version after upgrade: %q %v", out, err)
	}
	if out, err := do(auth.AuthString, "GET", "greeting"); err != nil || out != "hello" {
		t.Errorf("data after upgrade: %q %v", out, err)
	}

	// Deleting removes the server and its data.
	dop, err := client.DeleteInstance(ctx, &redispb.DeleteInstanceRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := do(auth.AuthString, "PING"); err == nil {
		t.Error("the server kept running after delete")
	}
	if entries, _ := os.ReadDir(dir + "/projects/my-project/redis/europe-west1"); len(entries) != 0 {
		t.Errorf("data left: %v", entries)
	}
}

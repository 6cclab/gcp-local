package gcp

// A snapshot restored while the stack runs, with a service whose data lives
// in a container: a Memorystore Redis server. Runs only with
// STACKYARD_DOCKER_TESTS=1 (it needs Docker and the redis image).

import (
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	redisapi "cloud.google.com/go/redis/apiv1"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/gcp/redis"
)

func TestSnapshotRestoresContainerData(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx := context.Background()
	s := newStack(t, 1)
	s.run("config", "test-project")
	s.start()
	defer s.stop()

	t.Setenv("GCP_LOCAL_HOME", s.home)
	rs, err := readRunState()
	if err != nil || rs == nil {
		t.Fatal(err)
	}
	client, err := redisapi.NewCloudRedisRESTClient(ctx, option.WithEndpoint(rs.URL("redis")), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const name = "projects/test-project/locations/europe-west1/instances/cache"
	op, err := client.CreateInstance(ctx, &redispb.CreateInstanceRequest{
		Parent: "projects/test-project/locations/europe-west1", InstanceId: "cache",
		Instance: &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_7_0",
			PersistenceConfig: &redispb.PersistenceConfig{PersistenceMode: redispb.PersistenceConfig_RDB, RdbSnapshotPeriod: redispb.PersistenceConfig_ONE_HOUR}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	// do runs a Redis command against the instance, wherever it listens now.
	do := func(args ...string) string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute) // a backstop for the server to come back
		for {
			inst, err := client.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name})
			if err == nil && inst.State == redispb.Instance_READY {
				out, err := redis.RESP{}.Do(ctx, net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port))), "", args...)
				if err == nil {
					return out
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("redis %v: instance %v, err %v", args, inst, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	do("SET", "greeting", "hello")
	s.run("snapshot", "save", "redis-base")
	do("SET", "greeting", "changed")
	do("SET", "later", "x")

	started := time.Now()
	s.run("snapshot", "restore", "redis-base")
	t.Logf("live restore with a Redis container: %s", time.Since(started).Round(time.Millisecond))

	if got := do("GET", "greeting"); got != "hello" {
		t.Errorf("greeting = %q after the restore, want hello", got)
	}
	if got := do("EXISTS", "later"); got != "0" {
		t.Errorf("a key set after the snapshot survived: EXISTS = %s", got)
	}
}

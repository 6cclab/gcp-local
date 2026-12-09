package elasticache_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/elasticache"
	"github.com/aws/aws-sdk-go-v2/service/elasticache/types"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
	"github.com/6cclab/stackyard/pkg/local"
)

func dockerEnv(t *testing.T) clientEnv {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run actual cache containers")
	}
	docker := &containers.Docker{}
	e := start(t, docker, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	e.ctx = ctx
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		key := local.StateKey(e.edge.StateDir)
		if err := docker.StopAll(cleanup, map[string]string{containers.LabelState: key, containers.LabelKind: "elasticache"}); err != nil {
			t.Error(err)
		}
		if err := docker.RemoveNetworks(cleanup, key); err != nil {
			t.Error(err)
		}
	})
	return e
}

func addr(endpoint *types.Endpoint) string {
	if endpoint == nil {
		return ""
	}
	return net.JoinHostPort(aws.ToString(endpoint.Address), strconv.Itoa(int(aws.ToInt32(endpoint.Port))))
}

func (e clientEnv) group(t *testing.T, id *string) types.ReplicationGroup {
	t.Helper()
	group := must(e.client.DescribeReplicationGroups(e.ctx, &sdk.DescribeReplicationGroupsInput{ReplicationGroupId: id}))(t).ReplicationGroups[0]
	if aws.ToString(group.Status) != "available" {
		t.Fatalf("group status = %s", aws.ToString(group.Status))
	}
	return group
}

func (e clientEnv) cluster(t *testing.T, id *string) types.CacheCluster {
	t.Helper()
	cluster := must(e.client.DescribeCacheClusters(e.ctx, &sdk.DescribeCacheClustersInput{CacheClusterId: id, ShowCacheNodeInfo: aws.Bool(true)}))(t).CacheClusters[0]
	if aws.ToString(cluster.CacheClusterStatus) != "available" {
		t.Fatalf("cluster status = %s", aws.ToString(cluster.CacheClusterStatus))
	}
	return cluster
}

func TestDockerReplicationAuthACLAndSnapshots(t *testing.T) {
	e := dockerEnv(t)
	c, ctx := e.client, e.ctx
	const token = "secure-local-token"
	const userPassword = "reader-local-password"
	groupID := aws.String("redis-store")
	aclID := aws.String("acl-group")
	must(c.CreateUser(ctx, &sdk.CreateUserInput{UserId: aws.String("reader"), UserName: aws.String("reader"), Engine: aws.String("REDIS"), AccessString: aws.String("on ~* +get"), Passwords: []string{userPassword}}))(t)
	must(c.CreateUser(ctx, &sdk.CreateUserInput{UserId: aws.String("default-user"), UserName: aws.String("default"), Engine: aws.String("REDIS"), AccessString: aws.String("on ~* +@all"), NoPasswordRequired: aws.Bool(true)}))(t)
	e.tick()
	must(c.CreateUserGroup(ctx, &sdk.CreateUserGroupInput{UserGroupId: aclID, Engine: aws.String("REDIS"), UserIds: []string{"reader", "default-user"}}))(t)
	e.tick()
	must(c.CreateReplicationGroup(ctx, &sdk.CreateReplicationGroupInput{ReplicationGroupId: groupID, ReplicationGroupDescription: aws.String("store"),
		Engine: aws.String("redis"), EngineVersion: aws.String("7.1"), NumCacheClusters: aws.Int32(2), AutomaticFailoverEnabled: aws.Bool(true),
		AuthToken: aws.String(token), TransitEncryptionEnabled: aws.Bool(true), UserGroupIds: []string{*aclID}}))(t)
	e.tick()
	node := e.group(t, groupID).NodeGroups[0]
	primary, reader := addr(node.PrimaryEndpoint), addr(node.ReaderEndpoint)
	if primary == reader {
		t.Fatalf("replica endpoint = %s", reader)
	}
	client := cacheserver.RESP{}
	t.Run("AUTH", func(t *testing.T) {
		if _, err := client.Do(ctx, primary, "", "PING"); err == nil || !strings.Contains(err.Error(), "NOAUTH") {
			t.Fatalf("unauthenticated reply: %v", err)
		}
		if value := must(client.Do(ctx, primary, token, "PING"))(t); value != "PONG" {
			t.Fatalf("PING = %q", value)
		}
	})
	t.Run("replication", func(t *testing.T) {
		must(client.Do(ctx, primary, token, "SET", "local-key", "cached"))(t)
		if count := must(client.Do(ctx, primary, token, "WAIT", "1", "15000"))(t); count != "1" {
			t.Fatalf("replica acknowledgments = %s", count)
		}
		if got := must(client.Do(ctx, reader, token, "GET", "local-key"))(t); got != "cached" {
			t.Fatalf("reader GET = %q", got)
		}
		if _, err := client.Do(ctx, reader, token, "SET", "other", "value"); err == nil || !strings.Contains(err.Error(), "READONLY") {
			t.Fatalf("replica write: %v", err)
		}
	})
	t.Run("ACL", func(t *testing.T) {
		if got := must(client.DoAs(ctx, primary, "reader", userPassword, "GET", "local-key"))(t); got != "cached" {
			t.Fatalf("ACL GET = %q", got)
		}
		if _, err := client.DoAs(ctx, primary, "reader", userPassword, "SET", "local-key", "denied"); err == nil || !strings.Contains(err.Error(), "NOPERM") {
			t.Fatalf("ACL write: %v", err)
		}
	})
	t.Run("snapshot copy and restore", func(t *testing.T) {
		snapshot, copyID, restored := aws.String("backup"), aws.String("backup-copy"), aws.String("restored")
		created := must(c.CreateSnapshot(ctx, &sdk.CreateSnapshotInput{ReplicationGroupId: groupID, SnapshotName: snapshot}))(t)
		if aws.ToString(created.Snapshot.SnapshotStatus) != "creating" {
			t.Fatalf("snapshot status = %s", aws.ToString(created.Snapshot.SnapshotStatus))
		}
		groups := must(c.DescribeReplicationGroups(ctx, &sdk.DescribeReplicationGroupsInput{ReplicationGroupId: groupID}))(t)
		if state := aws.ToString(groups.ReplicationGroups[0].Status); state != "snapshotting" {
			t.Fatalf("source status = %s", state)
		}
		e.tick()
		must(c.CopySnapshot(ctx, &sdk.CopySnapshotInput{SourceSnapshotName: snapshot, TargetSnapshotName: copyID}))(t)
		e.tick()
		must(c.DeleteSnapshot(ctx, &sdk.DeleteSnapshotInput{SnapshotName: snapshot}))(t)
		e.tick()
		must(c.CreateCacheCluster(ctx, &sdk.CreateCacheClusterInput{CacheClusterId: restored, Engine: aws.String("redis"), SnapshotName: copyID}))(t)
		e.tick()
		if got := must(client.Do(ctx, addr(e.cluster(t, restored).CacheNodes[0].Endpoint), "", "GET", "local-key"))(t); got != "cached" {
			t.Fatalf("restored GET = %q", got)
		}
	})
	t.Run("failover", func(t *testing.T) {
		must(c.TestFailover(ctx, &sdk.TestFailoverInput{ReplicationGroupId: groupID, NodeGroupId: aws.String("0001")}))(t)
		e.tick()
		node := e.group(t, groupID).NodeGroups[0]
		if addr(node.PrimaryEndpoint) != reader {
			t.Fatalf("new primary = %s", addr(node.PrimaryEndpoint))
		}
		must(client.Do(ctx, reader, token, "SET", "promoted", "yes"))(t)
	})
}

func TestDockerClusterMode(t *testing.T) {
	e := dockerEnv(t)
	id := aws.String("shards")
	must(e.client.CreateReplicationGroup(e.ctx, &sdk.CreateReplicationGroupInput{
		ReplicationGroupId: id, ReplicationGroupDescription: aws.String("two shards"), Engine: aws.String("redis"),
		NumNodeGroups: aws.Int32(2), ReplicasPerNodeGroup: aws.Int32(1), ClusterMode: types.ClusterModeEnabled,
	}))(t)
	e.tick()
	group := e.group(t, id)
	if len(group.NodeGroups) != 2 || group.ConfigurationEndpoint == nil {
		t.Fatalf("cluster groups = %#v", group)
	}
	client := cacheserver.RESP{}
	primary := addr(group.ConfigurationEndpoint)
	_, err := client.Do(e.ctx, primary, "", "SET", "foo", "bar") // foo hashes to slot 12182 on shard two.
	target := addr(group.NodeGroups[1].PrimaryEndpoint)
	if err == nil || !strings.Contains(err.Error(), "MOVED 12182 "+target) {
		t.Fatalf("redirect = %v, expected %s", err, target)
	}
	must(client.Do(e.ctx, target, "", "SET", "foo", "bar"))(t)
	if got := must(client.Do(e.ctx, target, "", "WAIT", "1", "3000"))(t); got != "1" {
		t.Fatalf("shard replica acknowledgments = %s", got)
	}
	if got := must(client.Do(e.ctx, target, "", "GET", "foo"))(t); got != "bar" {
		t.Fatalf("GET = %q", got)
	}
}

func TestDockerMemcachedNodes(t *testing.T) {
	e := dockerEnv(t)
	id := aws.String("cache")
	must(e.client.CreateCacheCluster(e.ctx, &sdk.CreateCacheClusterInput{CacheClusterId: id, Engine: aws.String("memcached"), NumCacheNodes: aws.Int32(2)}))(t)
	e.tick()
	cluster := e.cluster(t, id)
	if len(cluster.CacheNodes) != 2 {
		t.Fatalf("nodes = %d", len(cluster.CacheNodes))
	}
	for _, node := range cluster.CacheNodes {
		conn, err := net.DialTimeout("tcp", addr(node.Endpoint), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprintf(conn, "set k 0 0 1\r\nx\r\n"); err != nil {
			t.Fatal(err)
		}
		if got := must(bufio.NewReader(conn).ReadString('\n'))(t); got != "STORED\r\n" {
			t.Fatalf("set = %q", got)
		}
	}
}

func TestDockerValkeyServerless(t *testing.T) {
	e := dockerEnv(t)
	id := aws.String("serverless-valkey")
	must(e.client.CreateServerlessCache(e.ctx, &sdk.CreateServerlessCacheInput{ServerlessCacheName: id, Engine: aws.String("valkey")}))(t)
	e.tick()
	cache := must(e.client.DescribeServerlessCaches(e.ctx, &sdk.DescribeServerlessCachesInput{ServerlessCacheName: id}))(t).ServerlessCaches[0]
	if aws.ToString(cache.Status) != "available" {
		t.Fatalf("serverless state = %s", aws.ToString(cache.Status))
	}
	client := cacheserver.RESP{}
	info := must(client.Do(e.ctx, addr(cache.Endpoint), "", "INFO", "server"))(t)
	if !strings.Contains(info, "valkey_version:") {
		t.Fatalf("server is not Valkey: %s", info)
	}
	must(client.Do(e.ctx, addr(cache.Endpoint), "", "SET", "key", "value"))(t)
	if got := must(client.Do(e.ctx, addr(cache.ReaderEndpoint), "", "GET", "key"))(t); got != "value" {
		t.Fatalf("reader GET = %q", got)
	}
}

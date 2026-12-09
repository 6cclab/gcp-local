package elasticache_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/elasticache"
	"github.com/aws/aws-sdk-go-v2/service/elasticache/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/elasticache"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

type clientEnv struct {
	ctx    context.Context
	svc    *elasticache.Service
	clock  *awstest.Clock
	client *sdk.Client
	edge   *awstest.Stack
}

func start(t *testing.T, runtime containers.Runtime, client cacheserver.Client) clientEnv {
	t.Helper()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	svc := elasticache.Open(edge.StateDir, clock.Now, runtime, client)
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("elasticache", svc.Handler())
	return clientEnv{context.Background(), svc, clock, sdk.NewFromConfig(edge.Config()), edge}
}

func (e clientEnv) tick() {
	e.clock.Advance(time.Second)
	e.svc.Tick(e.ctx)
}

type readyClient struct{}

func (readyClient) Do(context.Context, string, string, ...string) (string, error) { return "", nil }

func must[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestClientCacheClusterLifecycle(t *testing.T) {
	fake := containerstest.New()
	t.Cleanup(func() { fake.StopAll(context.Background(), nil) })
	e := start(t, fake, readyClient{})
	c, ctx := e.client, e.ctx
	id := aws.String("test-cache")
	in := &sdk.CreateCacheClusterInput{CacheClusterId: id, Engine: aws.String("memcached"), NumCacheNodes: aws.Int32(2), CacheNodeType: aws.String("cache.t3.micro"),
		Tags: []types.Tag{{Key: aws.String("team"), Value: aws.String("platform")}}}
	created := must(c.CreateCacheCluster(ctx, in))(t).CacheCluster
	if aws.ToString(created.CacheClusterStatus) != "creating" {
		t.Fatalf("create: %#v", created)
	}
	_, err := c.CreateCacheCluster(ctx, in)
	requireCode(t, err, "CacheClusterAlreadyExists")
	listIn := &sdk.DescribeCacheClustersInput{CacheClusterId: id, ShowCacheNodeInfo: aws.Bool(true)}
	describe := func() types.CacheCluster { return must(c.DescribeCacheClusters(ctx, listIn))(t).CacheClusters[0] }
	e.tick()
	cluster := describe()
	if aws.ToString(cluster.CacheClusterStatus) != "available" || len(cluster.CacheNodes) != 2 || len(fake.Running()) != 2 {
		t.Fatalf("cluster = %#v, containers = %v", cluster, fake.Running())
	}
	if cluster.ConfigurationEndpoint == nil || aws.ToString(cluster.CacheNodes[0].Endpoint.Address) != "localhost" || aws.ToInt32(cluster.CacheNodes[0].Endpoint.Port) == aws.ToInt32(cluster.CacheNodes[1].Endpoint.Port) {
		t.Fatalf("configuration or node endpoints missing: %#v", cluster)
	}
	tags := must(c.ListTagsForResource(ctx, &sdk.ListTagsForResourceInput{ResourceName: cluster.ARN}))(t)
	if len(tags.TagList) != 1 || aws.ToString(tags.TagList[0].Value) != "platform" {
		t.Fatalf("tags = %#v", tags.TagList)
	}
	isolation := sdk.NewFromConfig(e.edge.ConfigAs("123456789012", "test", ""))
	_, err = isolation.DescribeCacheClusters(ctx, listIn)
	requireCode(t, err, "CacheClusterNotFound")
	updated := must(c.ModifyCacheCluster(ctx, &sdk.ModifyCacheClusterInput{CacheClusterId: id, NumCacheNodes: aws.Int32(3)}))(t)
	if aws.ToString(updated.CacheCluster.CacheClusterStatus) != "modifying" {
		t.Fatalf("modify = %#v", updated)
	}
	e.tick()
	if len(describe().CacheNodes) != 3 {
		t.Fatal("expected third node")
	}
	ports := func() []int32 {
		var out []int32
		for _, n := range describe().CacheNodes {
			out = append(out, aws.ToInt32(n.Endpoint.Port))
		}
		return out
	}
	before := ports()
	must(c.RebootCacheCluster(ctx, &sdk.RebootCacheClusterInput{CacheClusterId: id, CacheNodeIdsToReboot: []string{"0002"}}))(t)
	e.tick()
	after := ports()
	if !reflect.DeepEqual([]int32{before[0], before[2]}, []int32{after[0], after[2]}) {
		t.Fatal("reboot affected unrelated nodes")
	}
	deleting := must(c.DeleteCacheCluster(ctx, &sdk.DeleteCacheClusterInput{CacheClusterId: id}))(t)
	if aws.ToString(deleting.CacheCluster.CacheClusterStatus) != "deleting" {
		t.Fatalf("delete = %#v", deleting)
	}
	e.tick()
	_, err = c.DescribeCacheClusters(ctx, listIn)
	requireCode(t, err, "CacheClusterNotFound")
	if len(fake.Running()) != 0 {
		t.Fatalf("containers still running: %v", fake.Running())
	}
}

func TestClientReplicationGroupAndServerless(t *testing.T) {
	fake := containerstest.New()
	t.Cleanup(func() { fake.StopAll(context.Background(), nil) })
	e := start(t, fake, readyClient{})
	ctx, c := e.ctx, e.client
	id := aws.String("store")
	_, err := c.DescribeReplicationGroups(ctx, &sdk.DescribeReplicationGroupsInput{ReplicationGroupId: id})
	requireCode(t, err, "ReplicationGroupNotFoundFault")
	created := must(c.CreateReplicationGroup(ctx, &sdk.CreateReplicationGroupInput{ReplicationGroupId: id, ReplicationGroupDescription: aws.String("store"),
		NumCacheClusters: aws.Int32(2), AutomaticFailoverEnabled: aws.Bool(true)}))(t)
	if len(created.ReplicationGroup.MemberClusters) != 2 || aws.ToString(created.ReplicationGroup.Status) != "creating" {
		t.Fatalf("create group = %#v", created.ReplicationGroup)
	}
	e.tick()
	describe := func() types.ReplicationGroup {
		return must(c.DescribeReplicationGroups(ctx, &sdk.DescribeReplicationGroupsInput{ReplicationGroupId: id}))(t).ReplicationGroups[0]
	}
	before := describe().NodeGroups[0]
	must(c.TestFailover(ctx, &sdk.TestFailoverInput{ReplicationGroupId: id, NodeGroupId: aws.String("0001")}))(t)
	e.tick()
	after := describe().NodeGroups[0]
	if aws.ToInt32(before.ReaderEndpoint.Port) != aws.ToInt32(after.PrimaryEndpoint.Port) {
		t.Fatal("replica was not promoted")
	}
	must(c.CreateServerlessCache(ctx, &sdk.CreateServerlessCacheInput{ServerlessCacheName: id, Engine: aws.String("valkey")}))(t)
	e.tick()
	cache := must(c.DescribeServerlessCaches(ctx, &sdk.DescribeServerlessCachesInput{ServerlessCacheName: id}))(t).ServerlessCaches[0]
	if aws.ToString(cache.Status) != "available" || aws.ToString(cache.Endpoint.Address) != "localhost" {
		t.Fatalf("serverless cache = %#v", cache)
	}
}

func TestClientParameterAndSubnetGroups(t *testing.T) {
	e := start(t, nil, nil)
	ctx, c := e.ctx, e.client
	name := aws.String("cache-options")
	must(c.CreateCacheParameterGroup(ctx, &sdk.CreateCacheParameterGroupInput{CacheParameterGroupName: name, CacheParameterGroupFamily: aws.String("redis7"), Description: aws.String("Redis parameters")}))(t)
	must(c.ModifyCacheParameterGroup(ctx, &sdk.ModifyCacheParameterGroupInput{CacheParameterGroupName: name, ParameterNameValues: []types.ParameterNameValue{{ParameterName: aws.String("maxmemory-policy"), ParameterValue: aws.String("allkeys-lru")}}}))(t)
	out := must(c.DescribeCacheParameters(ctx, &sdk.DescribeCacheParametersInput{CacheParameterGroupName: name, Source: aws.String("user")}))(t)
	if len(out.Parameters) != 1 || aws.ToString(out.Parameters[0].ParameterValue) != "allkeys-lru" {
		t.Fatalf("parameters = %#v", out.Parameters)
	}
	must(c.ResetCacheParameterGroup(ctx, &sdk.ResetCacheParameterGroupInput{CacheParameterGroupName: name, ResetAllParameters: aws.Bool(true)}))(t)
	must(c.DeleteCacheParameterGroup(ctx, &sdk.DeleteCacheParameterGroupInput{CacheParameterGroupName: name}))(t)
	group := must(c.CreateCacheSubnetGroup(ctx, &sdk.CreateCacheSubnetGroupInput{CacheSubnetGroupName: name, CacheSubnetGroupDescription: aws.String("subnets"), SubnetIds: []string{"subnet-example"}}))(t)
	if len(group.CacheSubnetGroup.Subnets) != 1 || aws.ToString(group.CacheSubnetGroup.Subnets[0].SubnetIdentifier) != "subnet-example" {
		t.Fatalf("subnet group = %#v", group.CacheSubnetGroup)
	}
}

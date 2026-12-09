package eks_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/eks/types"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/eks"
	"github.com/6cclab/stackyard/pkg/aws/eks/ekstest"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func require[T any](t *testing.T, out T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func result[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(out T, err error) T { t.Helper(); return require(t, out, err) }
}

func TestClientLifecycle(t *testing.T) {
	ctx := t.Context()
	edge := awstest.New(t)
	clock := awstest.NewClock()
	runtime := containerstest.NewCluster()
	ready := false
	runtime.ExecFunc = func(ctx context.Context, c containers.Container, args ...string) ([]byte, error) {
		command := strings.Join(args, " ")
		switch {
		case strings.HasSuffix(command, "/readyz"):
			if ready {
				return []byte("ok"), nil
			}
			return nil, fmt.Errorf("starting")
		case strings.HasSuffix(command, "server-ca.crt"):
			return []byte("ca"), nil
		case strings.HasSuffix(command, "node-token"):
			return []byte("node-token"), nil
		case strings.Contains(command, "get nodes"):
			names, err := runtime.Running(ctx, map[string]string{containers.LabelKind: "eks"})
			if err != nil {
				return nil, err
			}
			nodes := core.NodeList{}
			for _, name := range names {
				nodes.Items = append(nodes.Items, core.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: core.NodeStatus{Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}}})
			}
			return json.Marshal(nodes)
		default:
			return []byte("{}"), nil
		}
	}
	svc := eks.Open(edge.StateDir, clock.Now, eks.Options{Runtime: runtime, Endpoint: func() string { return edge.URL }, Random: rand.New(rand.NewSource(1))})
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Error(err)
		}
	})
	edge.Edge.Handle("eks", svc.Handler())
	client := sdk.NewFromConfig(edge.Config())
	name := aws.String("sample")
	ng := aws.String("workers")
	created := result[*sdk.CreateClusterOutput](t)(client.CreateCluster(ctx, &sdk.CreateClusterInput{
		Name: name, RoleArn: aws.String("arn:aws:iam::000000000000:role/cluster"),
		ResourcesVpcConfig: &types.VpcConfigRequest{SubnetIds: []string{"subnet-a", "subnet-b"}},
		AccessConfig:       &types.CreateAccessConfigRequest{AuthenticationMode: types.AuthenticationModeApiAndConfigMap},
	}))
	if created.Cluster.Status != types.ClusterStatusCreating {
		t.Fatalf("status = %s", created.Cluster.Status)
	}
	svc.Tick(ctx)
	ready = true
	clock.Advance(time.Second)
	svc.Tick(ctx)
	described := result[*sdk.DescribeClusterOutput](t)(client.DescribeCluster(ctx, &sdk.DescribeClusterInput{Name: name}))
	if described.Cluster.Status != types.ClusterStatusActive || aws.ToString(described.Cluster.CertificateAuthority.Data) != "Y2E=" {
		t.Fatalf("cluster = %+v", described.Cluster)
	}

	addon := result[*sdk.CreateAddonOutput](t)(client.CreateAddon(ctx, &sdk.CreateAddonInput{ClusterName: name, AddonName: aws.String("coredns")}))
	if addon.Addon.Status != types.AddonStatusActive || aws.ToString(addon.Addon.AddonVersion) == "" {
		t.Fatalf("addon = %+v", addon.Addon)
	}
	updated := result[*sdk.UpdateClusterVersionOutput](t)(client.UpdateClusterVersion(ctx, &sdk.UpdateClusterVersionInput{Name: name, Version: aws.String("1.35")}))
	updateResult := result[*sdk.DescribeUpdateOutput](t)(client.DescribeUpdate(ctx, &sdk.DescribeUpdateInput{Name: name, UpdateId: updated.Update.Id}))
	if updateResult.Update.Status != types.UpdateStatusSuccessful {
		t.Fatalf("cluster update = %+v", updateResult.Update)
	}
	versioned := result[*sdk.DescribeClusterOutput](t)(client.DescribeCluster(ctx, &sdk.DescribeClusterInput{Name: name}))
	if aws.ToString(versioned.Cluster.Version) != "1.35" {
		t.Fatalf("version = %v", versioned.Cluster.Version)
	}
	other := sdk.NewFromConfig(edge.ConfigAs("111111111111", "test", ""))
	isolated := result[*sdk.ListClustersOutput](t)(other.ListClusters(ctx, &sdk.ListClustersInput{}))
	if len(isolated.Clusters) != 0 {
		t.Fatalf("cross-account listing = %v", isolated.Clusters)
	}

	result[*sdk.CreateNodegroupOutput](t)(client.CreateNodegroup(ctx, &sdk.CreateNodegroupInput{
		ClusterName: name, NodegroupName: ng, NodeRole: aws.String("arn:aws:iam::000000000000:role/node"),
		Subnets: []string{"subnet-a"}, ScalingConfig: &types.NodegroupScalingConfig{MinSize: aws.Int32(0), DesiredSize: aws.Int32(1), MaxSize: aws.Int32(3)},
		Labels: map[string]string{"team": "dev"}, Taints: []types.Taint{{Key: aws.String("test"), Effect: types.TaintEffectNoSchedule}},
	}))
	clock.Advance(time.Second)
	svc.Tick(ctx)
	group := result[*sdk.DescribeNodegroupOutput](t)(client.DescribeNodegroup(ctx, &sdk.DescribeNodegroupInput{ClusterName: name, NodegroupName: ng}))
	if group.Nodegroup.Status != types.NodegroupStatusActive || len(group.Nodegroup.Labels) != 1 {
		t.Fatalf("node group = %+v", group.Nodegroup)
	}
	runtime.Mu.Lock()
	agent := runtime.Started[len(runtime.Started)-1]
	runtime.Mu.Unlock()
	if !slices.Contains(agent.Args, "team=dev") || !slices.Contains(agent.Args, "test:NoSchedule") {
		t.Fatalf("agent args = %v", agent.Args)
	}
	update := result[*sdk.UpdateNodegroupConfigOutput](t)(client.UpdateNodegroupConfig(ctx, &sdk.UpdateNodegroupConfigInput{
		ClusterName: name, NodegroupName: ng, ScalingConfig: &types.NodegroupScalingConfig{DesiredSize: aws.Int32(2)},
	}))
	if update.Update.Status != types.UpdateStatusInProgress {
		t.Fatalf("update = %+v", update.Update)
	}
	clock.Advance(time.Second)
	svc.Tick(ctx)
	done := result[*sdk.DescribeUpdateOutput](t)(client.DescribeUpdate(ctx, &sdk.DescribeUpdateInput{Name: name, NodegroupName: ng, UpdateId: update.Update.Id}))
	if done.Update.Status != types.UpdateStatusSuccessful {
		t.Fatalf("update = %+v", done.Update)
	}
	nodes := result[[]string](t)(runtime.Running(ctx, map[string]string{containers.LabelKind: "eks"}))
	if len(nodes) != 3 {
		t.Fatalf("containers = %v", nodes)
	}
	result[*sdk.DeleteNodegroupOutput](t)(client.DeleteNodegroup(ctx, &sdk.DeleteNodegroupInput{ClusterName: name, NodegroupName: ng}))
	svc.Tick(ctx)
	result[*sdk.DeleteClusterOutput](t)(client.DeleteCluster(ctx, &sdk.DeleteClusterInput{Name: name}))
	svc.Tick(ctx)
	remaining := result[*sdk.ListClustersOutput](t)(client.ListClusters(ctx, &sdk.ListClustersInput{}))
	if len(remaining.Clusters) != 0 {
		t.Fatalf("remaining clusters: %v", remaining.Clusters)
	}
}

func TestTokenVerification(t *testing.T) {
	edge := awstest.New(t)
	now := awstest.NewClock().Now()
	id := awslocal.Identity{AccessKey: "ASIAEXAMPLETEST12345", Secret: "issuedSecret", Account: "111111111111",
		Arn: "arn:aws:sts::111111111111:assumed-role/reader/session", SessionToken: "session-token", Expires: now.Add(time.Minute)}
	if err := edge.Creds.Put(id); err != nil {
		t.Fatal(err)
	}
	credentials := aws.Credentials{AccessKeyID: id.AccessKey, SecretAccessKey: id.Secret, SessionToken: id.SessionToken}
	valid := result[string](t)(ekstest.Token(t.Context(), credentials, "us-east-1", "sample", time.Minute, now))
	for _, test := range []struct {
		name, cluster, token string
		at                   time.Time
		want                 bool
	}{
		{"valid", "sample", valid, now, true},
		{"other cluster", "other", valid, now, false},
		{"expired", "sample", valid, now.Add(time.Minute), false},
		{"invalid prefix", "sample", strings.TrimPrefix(valid, "k8s-aws-v1."), now, false},
		{"invalid URL", "sample", "k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte("file:///tmp")), now, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := eks.TokenRequest(test.token, test.cluster)
			var caller protocol.Caller
			if err == nil {
				caller, err = edge.Edge.VerifyEKSToken(request, test.at)
			}
			if test.want && (err != nil || caller.Arn != id.Arn) || !test.want && err == nil {
				t.Fatalf("caller = %+v, err = %v", caller, err)
			}
		})
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(valid, "k8s-aws-v1."))
	for _, edited := range [][]byte{bytes.Replace(raw, []byte("GetCallerIdentity"), []byte("AssumeRole"), 1), append(raw, []byte("&Action=GetCallerIdentity")...)} {
		if _, err := eks.TokenRequest("k8s-aws-v1."+base64.RawURLEncoding.EncodeToString(edited), "sample"); err == nil {
			t.Fatal("accepted a modified STS request")
		}
	}
}

package eks_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	sdk "github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/eks/types"
	iam "github.com/aws/aws-sdk-go-v2/service/iam"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/eks/ekstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDockerEKS(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run the Docker test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	runtime := &containers.Docker{}
	if err := runtime.Available(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := &awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1", VerifySignatures: true}
	st := result[*stack.Stack](t)(stack.Open(cfg, stack.Options{Runtime: runtime}))
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	tickerCtx, stopTicks := context.WithCancel(ctx)
	tickerDone := make(chan struct{})
	go func() { defer close(tickerDone); st.Run(tickerCtx) }()
	defer func() { stopTicks(); <-tickerDone }()

	key := aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}
	clientConfig := aws.Config{Region: cfg.DefaultRegion, BaseEndpoint: aws.String(server.URL), HTTPClient: http.DefaultClient,
		Credentials: credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, "")}
	client := sdk.NewFromConfig(clientConfig)
	iamClient := iam.NewFromConfig(clientConfig)
	name := aws.String("docker-eks")
	arn := aws.String("arn:aws:iam::000000000000:role/example")
	result[*sdk.CreateClusterOutput](t)(client.CreateCluster(ctx, &sdk.CreateClusterInput{
		Name: name, RoleArn: arn, ResourcesVpcConfig: &types.VpcConfigRequest{SubnetIds: []string{"subnet-a", "subnet-b"}},
		AccessConfig: &types.CreateAccessConfigRequest{AuthenticationMode: types.AuthenticationModeApiAndConfigMap},
	}))
	var cluster *types.Cluster
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		out, err := client.DescribeCluster(ctx, &sdk.DescribeClusterInput{Name: name})
		if err != nil {
			return false, err
		}
		cluster = out.Cluster
		return cluster.Status == types.ClusterStatusActive, nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Log("cluster is active")

	const reader = "111111111111"
	principal := aws.String("arn:aws:iam::" + reader + ":root")
	result[*sdk.CreateAccessEntryOutput](t)(client.CreateAccessEntry(ctx, &sdk.CreateAccessEntryInput{
		ClusterName: name, PrincipalArn: principal,
	}))
	result[*sdk.AssociateAccessPolicyOutput](t)(client.AssociateAccessPolicy(ctx, &sdk.AssociateAccessPolicyInput{
		ClusterName: name, PrincipalArn: principal, PolicyArn: aws.String("arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy"),
		AccessScope: &types.AccessScope{Type: types.AccessScopeTypeCluster},
	}))
	token := result[string](t)(ekstest.Token(ctx, aws.Credentials{AccessKeyID: reader, SecretAccessKey: "test"}, cfg.DefaultRegion, *name, 10*time.Minute, time.Now()))
	kube, err := ekstest.Kubernetes(cluster, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) != 1 {
		t.Fatalf("initial Kubernetes nodes: %v, %v", nodes, err)
	}

	groupName := aws.String("workers")
	result[*sdk.CreateNodegroupOutput](t)(client.CreateNodegroup(ctx, &sdk.CreateNodegroupInput{
		ClusterName: name, NodegroupName: groupName, NodeRole: arn, Subnets: []string{"subnet-a"}, Labels: map[string]string{"test": "docker"},
		ScalingConfig: &types.NodegroupScalingConfig{DesiredSize: aws.Int32(1), MinSize: aws.Int32(1), MaxSize: aws.Int32(1)},
	}))
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		group, err := client.DescribeNodegroup(ctx, &sdk.DescribeNodegroupInput{ClusterName: name, NodegroupName: groupName})
		return err == nil && group.Nodegroup.Status == types.NodegroupStatusActive, err
	}); err != nil {
		t.Fatal(err)
	}
	nodes, err = kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "test=docker"})
	if err != nil || len(nodes.Items) != 1 {
		t.Fatalf("worker Kubernetes nodes: %v, %v", nodes, err)
	}
	t.Log("worker node is ready and accessible through the access entry")
	t.Run("kubeconfig", func(t *testing.T) { checkKubeconfig(t, ctx, server.URL, *name, cfg.DefaultRegion) })

	const configMapReader = "222222222222"
	_, err = kube.CoreV1().ConfigMaps("kube-system").Create(ctx, &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "aws-auth"}, Data: map[string]string{"mapUsers": `- userarn: arn:aws:iam::222222222222:root
  username: config-map-reader
  groups:
  - system:masters
`},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	configMapToken := result[string](t)(ekstest.Token(ctx, aws.Credentials{AccessKeyID: configMapReader, SecretAccessKey: "test"}, cfg.DefaultRegion, *name, 10*time.Minute, time.Now()))
	configMapClient, err := ekstest.Kubernetes(cluster, configMapToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configMapClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err != nil {
		t.Fatalf("aws-auth ConfigMap: %v", err)
	}

	issuer := cluster.Identity.Oidc.Issuer
	provider := result[*iam.CreateOpenIDConnectProviderOutput](t)(iamClient.CreateOpenIDConnectProvider(ctx, &iam.CreateOpenIDConnectProviderInput{
		Url: issuer, ClientIDList: []string{"sts.amazonaws.com"},
	}))
	trust := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRoleWithWebIdentity","Principal":{"Federated":%q},"Condition":{"StringEquals":{%q:"system:serviceaccount:default:irsa"}}}]}`,
		*provider.OpenIDConnectProviderArn, strings.TrimPrefix(*issuer, "https://")+":sub")
	irsaRole := result[*iam.CreateRoleOutput](t)(iamClient.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("irsa"), AssumeRolePolicyDocument: aws.String(trust)}))
	identityRole := result[*iam.CreateRoleOutput](t)(iamClient.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("pod-identity"), AssumeRolePolicyDocument: aws.String(
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"pods.eks.amazonaws.com"}}]}`)}))
	result[*sdk.CreatePodIdentityAssociationOutput](t)(client.CreatePodIdentityAssociation(ctx, &sdk.CreatePodIdentityAssociationInput{
		ClusterName: name, Namespace: aws.String("default"), ServiceAccount: aws.String("pod-identity"), RoleArn: identityRole.Role.Arn,
	}))
	for _, test := range []struct{ name, role, arn string }{
		{"irsa", *irsaRole.Role.Arn, "arn:aws:sts::000000000000:assumed-role/irsa/from-pod"},
		{"pod-identity", "", "arn:aws:sts::000000000000:assumed-role/pod-identity/aws-local"},
	} {
		t.Run(test.name, func(t *testing.T) {
			sa := &core.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: test.name}}
			if test.role != "" {
				sa.Annotations = map[string]string{"eks.amazonaws.com/role-arn": test.role}
			}
			if _, err := kube.CoreV1().ServiceAccounts("default").Create(ctx, sa, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			output, err := ekstest.PodOutput(ctx, kube, test.name, test.name, ekstest.CallerIdentityScript)
			if err != nil || output != test.arn {
				t.Fatalf("GetCallerIdentity: %s, %v", output, err)
			}
		})
	}

	result[*sdk.DeleteNodegroupOutput](t)(client.DeleteNodegroup(ctx, &sdk.DeleteNodegroupInput{ClusterName: name, NodegroupName: groupName}))
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		out, err := client.ListNodegroups(ctx, &sdk.ListNodegroupsInput{ClusterName: name})
		return err == nil && len(out.Nodegroups) == 0, err
	}); err != nil {
		t.Fatal(err)
	}
	result[*sdk.DeleteClusterOutput](t)(client.DeleteCluster(ctx, &sdk.DeleteClusterInput{Name: name}))
	if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		out, err := client.ListClusters(ctx, &sdk.ListClustersInput{})
		return err == nil && len(out.Clusters) == 0, err
	}); err != nil {
		t.Fatal(err)
	}
}

func checkKubeconfig(t *testing.T, ctx context.Context, endpoint, cluster, region string) {
	t.Helper()
	awsCLI, err := exec.LookPath("aws")
	if err != nil {
		t.Skip("aws CLI is not installed")
	}
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl is not installed")
	}
	home := t.TempDir()
	kubeconfig := filepath.Join(home, "config")
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "AWS_ENDPOINT_URL=" + endpoint,
		"AWS_ACCESS_KEY_ID=test", "AWS_SECRET_ACCESS_KEY=test", "AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null",
		"AWS_EC2_METADATA_DISABLED=true", "AWS_DEFAULT_REGION=" + region, "KUBECONFIG=" + kubeconfig}
	run := func(path string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", path, args, err, out)
		}
		return string(out)
	}
	run(awsCLI, "eks", "update-kubeconfig", "--name", cluster, "--region", region)
	out := run(kubectl, "get", "nodes", "-l", "test=docker", "-o", "name")
	if !strings.HasPrefix(out, "node/") {
		t.Fatalf("kubectl output: %s", out)
	}
}

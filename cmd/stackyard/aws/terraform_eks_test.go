package aws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	sdk "github.com/aws/aws-sdk-go-v2/service/eks"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/6cclab/stackyard/pkg/aws/eks/ekstest"
)

func init() {
	awsExamples = append(awsExamples, awsExample{dir: "eks", resources: 7, docker: true,
		imports: []importCheck{
			{"aws_eks_cluster.local", "local-eks", []string{"local-eks", "certificate_authority"}},
			{"aws_eks_node_group.workers", "local-eks:workers", []string{"workers", "scaling_config"}},
			{"aws_eks_access_entry.root", "local-eks:arn:aws:iam::000000000000:root", []string{"local-readers"}},
			{"aws_iam_openid_connect_provider.cluster", "output:oidc_provider_arn", []string{"sts.amazonaws.com"}},
		},
		check: checkTerraformEKS,
	})
}

func checkTerraformEKS(t *testing.T, inst *instance, _ func(...string) string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	key := aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}
	cfg := aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(inst.url), Credentials: credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, "")}
	cluster, err := sdk.NewFromConfig(cfg).DescribeCluster(ctx, &sdk.DescribeClusterInput{Name: aws.String("local-eks")})
	if err != nil {
		t.Fatal(err)
	}
	token, err := ekstest.Token(ctx, key, cfg.Region, "local-eks", 10*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	kube, err := ekstest.Kubernetes(cluster.Cluster, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "workload=example"})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes.Items) != 1 {
		t.Fatalf("worker nodes: %d", len(nodes.Items))
	}
	sa := &core.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "terraform-irsa", Annotations: map[string]string{
		"eks.amazonaws.com/role-arn": "arn:aws:iam::000000000000:role/local-eks-irsa",
	}}}
	if _, err := kube.CoreV1().ServiceAccounts("default").Create(ctx, sa, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	output, err := ekstest.PodOutput(ctx, kube, "terraform-irsa", "terraform-irsa", ekstest.CallerIdentityScript)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "arn:aws:sts::000000000000:assumed-role/local-eks-irsa/from-pod") {
		t.Fatalf("pod STS response: %s", output)
	}
}

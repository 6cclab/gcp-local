package aws

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/elasticache"

	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "elasticache", resources: 5,
		imports: []importCheck{
			{"aws_elasticache_cluster.memcached", "local-memcached", []string{`"memcached"`}},
			{"aws_elasticache_replication_group.redis", "local-redis", []string{`"local-redis"`}},
			{"aws_elasticache_parameter_group.redis", "local-redis", []string{`"allkeys-lru"`}},
			{"aws_elasticache_user.default", "local-default", []string{`"default"`}},
			{"aws_elasticache_user_group.redis", "local-users", []string{`"local-default"`}},
		},
		check: checkElastiCache,
	})
}

func checkElastiCache(t *testing.T, inst *instance, tf func(...string) string) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := elasticache.NewFromConfig(aws.Config{
		BaseEndpoint: aws.String(inst.url), Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
	out, err := c.DescribeReplicationGroups(ctx, &elasticache.DescribeReplicationGroupsInput{ReplicationGroupId: aws.String("local-redis")})
	if err != nil {
		t.Fatal(err)
	}
	nodeGroup := out.ReplicationGroups[0].NodeGroups[0]
	reader := nodeGroup.ReaderEndpoint
	if host := strings.TrimSpace(tf("output", "-raw", "reader")); host != aws.ToString(reader.Address) {
		t.Fatalf("reader hostname = %q", host)
	}
	primaryEndpoint := nodeGroup.PrimaryEndpoint
	if host := strings.TrimSpace(tf("output", "-raw", "primary")); host != aws.ToString(primaryEndpoint.Address) {
		t.Fatalf("primary hostname = %q", host)
	}
	primary := net.JoinHostPort(aws.ToString(primaryEndpoint.Address), strconv.Itoa(int(aws.ToInt32(primaryEndpoint.Port))))
	addr := net.JoinHostPort(aws.ToString(reader.Address), strconv.Itoa(int(aws.ToInt32(reader.Port))))
	if primary == addr {
		t.Fatal("reader and primary share an endpoint")
	}
	client := cacheserver.RESP{}
	const token = "local-example-token-123"
	if _, err := client.Do(ctx, primary, token, "SET", "terraform", "replicated"); err != nil {
		t.Fatal(err)
	}
	if got, err := client.Do(ctx, addr, token, "GET", "terraform"); err != nil || got != "replicated" {
		// The replica can still be synchronizing when Terraform finishes.
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for got != "replicated" || err != nil {
			select {
			case <-ctx.Done():
				t.Fatalf("read from replica = %q, %v", got, err)
			case <-ticker.C:
				got, err = client.Do(ctx, addr, token, "GET", "terraform")
			}
		}
	}
}

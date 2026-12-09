package aws

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/containers"
)

func init() {
	awsExamples = append(awsExamples,
		awsExample{dir: "vpc", resources: 14,
			env:     func(*testing.T) []string { return []string{awslocal.EnvEC2InstanceContainers + "=off"} },
			imports: []importCheck{{"aws_vpc.example", "output:vpc_id", []string{"10.40.0.0/16", "example-vpc"}}},
		},
		awsExample{dir: "ec2", resources: 3, env: dockerEC2Example, check: checkEC2Example,
			imports: []importCheck{{"aws_instance.example", "output:instance_id", []string{"t3.micro", "example-ec2-instance"}}},
		},
	)
}

func dockerEC2Example(t *testing.T) []string {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to boot the EC2 Terraform example")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := (&containers.Docker{}).Available(ctx); err != nil {
		t.Fatal(err)
	}
	return []string{awslocal.EnvEC2InstanceContainers + "=on"}
}

func checkEC2Example(t *testing.T, inst *instance, tf func(...string) string) {
	t.Helper()
	client := ec2.NewFromConfig(aws.Config{Region: awslocal.DefaultRegion, BaseEndpoint: aws.String(inst.url),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	id := strings.TrimSpace(tf("output", "-raw", "instance_id"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		out, err := client.GetConsoleOutput(ctx, &ec2.GetConsoleOutputInput{InstanceId: &id})
		if err != nil {
			t.Fatal(err)
		}
		data, err := base64.StdEncoding.DecodeString(aws.ToString(out.Output))
		if err != nil {
			t.Fatal(err)
		}
		console := string(data)
		if strings.Contains(console, "EC2 user data ran") && strings.Contains(console, "EC2 received role credentials for example-ec2-instance") {
			t.Log("Instance console confirmed user data and IMDSv2 role credentials")
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("boot did not report user data and role credentials:\n%s", console)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

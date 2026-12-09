package ec2_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

type clientEnv struct {
	t      *testing.T
	ctx    context.Context
	stack  *stack.Stack
	clock  *awstest.Clock
	cfg    aws.Config
	client *ec2.Client
}

func openClient(t *testing.T, runtime containers.Runtime) clientEnv {
	t.Helper()
	clock := awstest.NewClock()
	cfg := awslocal.DefaultConfig()
	cfg.StateDir = t.TempDir()
	cfg.IAMEnforcement = "enforce"
	s, err := stack.Open(cfg, stack.Options{Runtime: runtime, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(s.Edge)
	t.Cleanup(server.Close)
	s.SetEndpoint(server.URL)
	clientConfig := aws.Config{Region: cfg.DefaultRegion, BaseEndpoint: aws.String(server.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	return clientEnv{t, t.Context(), s, clock, clientConfig, ec2.NewFromConfig(clientConfig)}
}

func (e clientEnv) advance(by time.Duration) {
	e.clock.Advance(by)
	e.stack.Tick(e.ctx)
}

func require[T any](t *testing.T, out T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func checked[T any](out T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); return require(t, out, err) }
}

func code(t *testing.T, err error, want string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != want {
		t.Fatalf("error = %v, want %s", err, want)
	}
}

func TestVPCDefaultsAndAllocation(t *testing.T) {
	e := openClient(t, containerstest.New())
	c, ctx := e.client, e.ctx
	def := checked(c.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{Filters: []types.Filter{{Name: aws.String("is-default"), Values: []string{"true"}}}}))(t)
	if len(def.Vpcs) != 1 || !aws.ToBool(def.Vpcs[0].IsDefault) {
		t.Fatalf("default VPCs = %+v", def.Vpcs)
	}
	defID := aws.ToString(def.Vpcs[0].VpcId)
	subnets := checked(c.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{Filters: []types.Filter{{Name: aws.String("vpc-id"), Values: []string{defID}}}}))(t)
	var zones []string
	for _, sub := range subnets.Subnets {
		if !aws.ToBool(sub.DefaultForAz) || !aws.ToBool(sub.MapPublicIpOnLaunch) {
			t.Fatalf("default subnet = %+v", sub)
		}
		zones = append(zones, aws.ToString(sub.AvailabilityZone))
	}
	sort.Strings(zones)
	if strings.Join(zones, ",") != "us-east-1a,us-east-1b,us-east-1c" {
		t.Fatalf("default zones = %v", zones)
	}
	groups := checked(c.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []types.Filter{{Name: aws.String("vpc-id"), Values: []string{defID}}}}))(t)
	if len(groups.SecurityGroups) != 1 || aws.ToString(groups.SecurityGroups[0].GroupName) != "default" {
		t.Fatalf("default groups = %+v", groups.SecurityGroups)
	}
	otherConfig := e.cfg
	otherConfig.Credentials = credentials.NewStaticCredentialsProvider("111111111111", "test", "")
	other := checked(ec2.NewFromConfig(otherConfig).DescribeVpcs(ctx, &ec2.DescribeVpcsInput{}))(t)
	if len(other.Vpcs) != 1 || aws.ToString(other.Vpcs[0].VpcId) == defID {
		t.Fatalf("other account VPCs = %+v", other.Vpcs)
	}

	_, err := c.CreateVpc(ctx, &ec2.CreateVpcInput{DryRun: aws.Bool(true), CidrBlock: aws.String("10.50.0.0/16")})
	code(t, err, "DryRunOperation")
	_, err = c.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.50.0.0/30")})
	code(t, err, "InvalidParameterValue")
	_, err = c.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{"vpc-00000000000000000"}})
	code(t, err, "InvalidVpcID.NotFound")
	v := checked(c.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.50.0.0/16"),
		TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeVpc, Tags: []types.Tag{{Key: aws.String("Name"), Value: aws.String("test-vpc")}}}},
	}))(t).Vpc
	if !regexp.MustCompile(`^vpc-[0-9a-f]{17}$`).MatchString(aws.ToString(v.VpcId)) || len(v.Tags) != 1 {
		t.Fatalf("created VPC = %+v", v)
	}
	vpcs := checked(c.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{Filters: []types.Filter{{Name: aws.String("tag:Name"), Values: []string{"test-*"}}}}))(t)
	if len(vpcs.Vpcs) != 1 || aws.ToString(vpcs.Vpcs[0].VpcId) != aws.ToString(v.VpcId) {
		t.Fatalf("filtered VPCs = %+v", vpcs.Vpcs)
	}

	sub := checked(c.CreateSubnet(ctx, &ec2.CreateSubnetInput{VpcId: v.VpcId, CidrBlock: aws.String("10.50.0.0/28")}))(t).Subnet
	_, err = c.DeleteVpc(ctx, &ec2.DeleteVpcInput{VpcId: v.VpcId})
	code(t, err, "DependencyViolation")
	_, err = c.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: sub.SubnetId, PrivateIpAddress: aws.String("10.50.0.3")})
	code(t, err, "InvalidParameterValue")
	first := checked(c.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: sub.SubnetId}))(t).NetworkInterface
	second := checked(c.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: sub.SubnetId}))(t).NetworkInterface
	if aws.ToString(first.PrivateIpAddress) != "10.50.0.4" || aws.ToString(second.PrivateIpAddress) != "10.50.0.5" {
		t.Fatalf("allocated %v and %v", first.PrivateIpAddress, second.PrivateIpAddress)
	}
	_, err = c.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: sub.SubnetId, PrivateIpAddress: first.PrivateIpAddress})
	code(t, err, "InvalidIPAddress.InUse")
	got := checked(c.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{aws.ToString(sub.SubnetId)}}))(t)
	if aws.ToInt32(got.Subnets[0].AvailableIpAddressCount) != 9 {
		t.Fatalf("available addresses = %v", got.Subnets[0].AvailableIpAddressCount)
	}
	checked(c.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: first.NetworkInterfaceId}))(t)
	reused := checked(c.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: sub.SubnetId}))(t).NetworkInterface
	if aws.ToString(reused.PrivateIpAddress) != aws.ToString(first.PrivateIpAddress) {
		t.Fatalf("reused address = %v", reused.PrivateIpAddress)
	}
}

func (e clientEnv) profile(name string) {
	client := iam.NewFromConfig(e.cfg)
	checked(client.CreateRole(e.ctx, &iam.CreateRoleInput{RoleName: &name, AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`)}))(e.t)
	checked(client.CreateInstanceProfile(e.ctx, &iam.CreateInstanceProfileInput{InstanceProfileName: &name}))(e.t)
	checked(client.AddRoleToInstanceProfile(e.ctx, &iam.AddRoleToInstanceProfileInput{InstanceProfileName: &name, RoleName: &name}))(e.t)
}
func (e clientEnv) launch(script, name string) *ec2.RunInstancesOutput {
	return checked(e.client.RunInstances(e.ctx, &ec2.RunInstancesInput{
		ImageId: aws.String("resolve:ssm:/aws/service/debian/release/12/latest/amd64"), MinCount: aws.Int32(1), MaxCount: aws.Int32(1), InstanceType: types.InstanceTypeT3Micro,
		UserData: aws.String(base64.StdEncoding.EncodeToString([]byte(script))), IamInstanceProfile: &types.IamInstanceProfileSpecification{Name: &name},
		MetadataOptions:   &types.InstanceMetadataOptionsRequest{HttpTokens: types.HttpTokensStateRequired},
		TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeInstance, Tags: []types.Tag{{Key: aws.String("Name"), Value: aws.String("guest")}}}},
	}))(e.t)
}
func (e clientEnv) state(id string, want types.InstanceStateName) types.Instance {
	e.t.Helper()
	got := checked(e.client.DescribeInstances(e.ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}}))(e.t)
	if len(got.Reservations) != 1 || len(got.Reservations[0].Instances) != 1 {
		e.t.Fatalf("reservations = %+v", got.Reservations)
	}
	vm := got.Reservations[0].Instances[0]
	if vm.State.Name != want {
		e.t.Fatalf("state = %s, want %s", vm.State.Name, want)
	}
	return vm
}

func TestInstanceLifecycleAndMetadata(t *testing.T) {
	fake := containerstest.New()
	e := openClient(t, fake)
	e.profile("sdk-guest")
	script := "#!/bin/sh\necho hello\n"
	run := e.launch(script, "sdk-guest")
	if len(run.Instances) != 1 {
		t.Fatalf("RunInstances = %+v", run)
	}
	v := run.Instances[0]
	id := aws.ToString(v.InstanceId)
	if !regexp.MustCompile(`^i-[0-9a-f]{17}$`).MatchString(id) || v.State.Name != types.InstanceStateNamePending || len(v.BlockDeviceMappings) != 1 || v.IamInstanceProfile == nil {
		t.Fatalf("pending instance = %+v", v)
	}
	e.advance(time.Second)
	e.state(id, types.InstanceStateNameRunning)
	fake.Mu.Lock()
	got := append([]containers.Container(nil), fake.Started...)
	fake.Mu.Unlock()
	if len(got) != 1 || got[0].Image != "debian:12" || got[0].Env["AWS_ENDPOINT_URL"] == "" || got[0].User != "0:0" {
		t.Fatalf("guest starts = %+v", got)
	}
	container := got[0]
	for host, mount := range container.Mounts {
		if mount == "/run/local-vm/startup:ro" {
			data, err := os.ReadFile(filepath.Join(host, "20-user-data"))
			if string(data) != script || err != nil {
				t.Fatalf("boot script = %q, %v", data, err)
			}
		}
	}
	metadataURL := strings.Replace(container.Env["AWS_EC2_METADATA_SERVICE_ENDPOINT"], "host.docker.internal", "127.0.0.1", 1)
	request := func(method, path, token string, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(e.ctx, method, metadataURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if method == http.MethodPut {
			req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "1")
		}
		if token != "" {
			req.Header.Set("X-aws-ec2-metadata-token", token)
		}
		resp := checked(http.DefaultClient.Do(req))(t)
		defer resp.Body.Close()
		body := checked(io.ReadAll(resp.Body))(t)
		if resp.StatusCode != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, resp.StatusCode, body, want)
		}
		return string(body)
	}
	request(http.MethodGet, "/latest/meta-data/instance-id", "", 401)
	token := request(http.MethodPut, "/latest/api/token", "", 200)
	if got := request(http.MethodGet, "/latest/meta-data/instance-id", token, 200); got != id {
		t.Fatalf("metadata instance ID = %s", got)
	}
	if got := request(http.MethodGet, "/latest/user-data", token, 200); got != script {
		t.Fatalf("metadata user data = %s", got)
	}
	if got := request(http.MethodGet, "/latest/meta-data/iam/security-credentials/", token, 200); strings.TrimSpace(got) != "sdk-guest" {
		t.Fatalf("metadata role = %s", got)
	}
	var creds struct{ AccessKeyId, SecretAccessKey, Token string }
	if err := json.Unmarshal([]byte(request(http.MethodGet, "/latest/meta-data/iam/security-credentials/sdk-guest", token, 200)), &creds); err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.Credentials = credentials.NewStaticCredentialsProvider(creds.AccessKeyId, creds.SecretAccessKey, creds.Token)
	cfg.BaseEndpoint = aws.String(strings.Replace(container.Env["AWS_ENDPOINT_URL"], "host.docker.internal", "127.0.0.1", 1))
	if u, err := url.Parse(aws.ToString(cfg.BaseEndpoint)); err != nil || u.Host == "" {
		t.Fatalf("invalid guest edge address: %v", err)
	}
	who := checked(sts.NewFromConfig(cfg).GetCallerIdentity(e.ctx, &sts.GetCallerIdentityInput{}))(t)
	if !strings.Contains(aws.ToString(who.Arn), ":assumed-role/sdk-guest/") {
		t.Fatalf("guest caller = %+v", who)
	}
	e.advance(time.Second)
	request(http.MethodGet, "/latest/user-data", token, 401)
	filtered := checked(e.client.DescribeInstances(e.ctx, &ec2.DescribeInstancesInput{Filters: []types.Filter{
		{Name: aws.String("instance-state-name"), Values: []string{"running"}},
		{Name: aws.String("tag:Name"), Values: []string{"gue*"}},
	}}))(t)
	if len(filtered.Reservations) != 1 || len(filtered.Reservations[0].Instances) != 1 {
		t.Fatalf("filtered reservations = %+v", filtered.Reservations)
	}
	console := checked(e.client.GetConsoleOutput(e.ctx, &ec2.GetConsoleOutputInput{InstanceId: &id}))(t)
	if data, err := base64.StdEncoding.DecodeString(aws.ToString(console.Output)); err != nil || !strings.Contains(string(data), "started debian:12") {
		t.Fatalf("console = %q, %v", data, err)
	}
	ids := []string{id}
	checked(e.client.StopInstances(e.ctx, &ec2.StopInstancesInput{InstanceIds: ids}))(t)
	e.state(id, types.InstanceStateNameStopping)
	e.advance(time.Second)
	e.state(id, types.InstanceStateNameStopped)
	checked(e.client.StartInstances(e.ctx, &ec2.StartInstancesInput{InstanceIds: ids}))(t)
	e.state(id, types.InstanceStateNamePending)
	e.advance(time.Second)
	e.state(id, types.InstanceStateNameRunning)
	checked(e.client.TerminateInstances(e.ctx, &ec2.TerminateInstancesInput{InstanceIds: ids}))(t)
	e.state(id, types.InstanceStateNameShuttingDown)
	e.advance(time.Second)
	e.state(id, types.InstanceStateNameTerminated)
	e.advance(time.Hour)
	_, err := e.client.DescribeInstances(e.ctx, &ec2.DescribeInstancesInput{InstanceIds: ids})
	code(t, err, "InvalidInstanceID.NotFound")
}

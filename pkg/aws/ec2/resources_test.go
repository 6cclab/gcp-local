package ec2_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestSecondaryCIDRAndSecurityGroupRules(t *testing.T) {
	e := openClient(t, containerstest.New())
	c, ctx := e.client, e.ctx
	vpc := checked(c.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.64.0.0/16")}))(t).Vpc
	cidr := checked(c.AssociateVpcCidrBlock(ctx, &ec2.AssociateVpcCidrBlockInput{
		VpcId: vpc.VpcId, CidrBlock: aws.String("10.65.10.2/24"),
	}))(t).CidrBlockAssociation
	if aws.ToString(cidr.CidrBlock) != "10.65.10.0/24" {
		t.Fatalf("associated CIDR = %+v", cidr)
	}
	subnet := checked(c.CreateSubnet(ctx, &ec2.CreateSubnetInput{VpcId: vpc.VpcId, CidrBlock: aws.String("10.65.10.0/28")}))(t).Subnet
	_, err := c.DisassociateVpcCidrBlock(ctx, &ec2.DisassociateVpcCidrBlockInput{AssociationId: cidr.AssociationId})
	code(t, err, "DependencyViolation")
	g := checked(c.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		VpcId: vpc.VpcId, GroupName: aws.String("web"), Description: aws.String("web rules"),
	}))(t)
	permission := types.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(443), ToPort: aws.Int32(443),
		IpRanges: []types.IpRange{{CidrIp: aws.String("10.65.10.3/28"), Description: aws.String("web subnet")}}}
	rule := checked(c.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: g.GroupId, IpPermissions: []types.IpPermission{permission},
	}))(t).SecurityGroupRules[0]
	if !strings.HasPrefix(aws.ToString(rule.SecurityGroupRuleId), "sgr-") || aws.ToString(rule.CidrIpv4) != "10.65.10.0/28" {
		t.Fatalf("rule = %+v", rule)
	}
	_, err = c.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{GroupId: g.GroupId, IpPermissions: []types.IpPermission{permission}})
	code(t, err, "InvalidPermission.Duplicate")
	got := checked(c.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{aws.ToString(g.GroupId)}}))(t)
	if rules := got.SecurityGroups[0].IpPermissions; len(rules) != 1 || aws.ToString(rules[0].IpRanges[0].Description) != "web subnet" {
		t.Fatalf("group rules = %+v", rules)
	}
	checked(c.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{
		GroupId: g.GroupId, SecurityGroupRuleIds: []string{aws.ToString(rule.SecurityGroupRuleId)},
	}))(t)
	checked(c.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: g.GroupId}))(t)
	checked(c.DeleteSubnet(ctx, &ec2.DeleteSubnetInput{SubnetId: subnet.SubnetId}))(t)
	checked(c.DisassociateVpcCidrBlock(ctx, &ec2.DisassociateVpcCidrBlockInput{AssociationId: cidr.AssociationId}))(t)
	checked(c.DeleteVpc(ctx, &ec2.DeleteVpcInput{VpcId: vpc.VpcId}))(t)
}

func TestLaunchTemplateAndEBS(t *testing.T) {
	e := openClient(t, containerstest.New())
	c, ctx := e.client, e.ctx
	images := checked(c.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners:  []string{"136693071363"},
		Filters: []types.Filter{{Name: aws.String("name"), Values: []string{"debian-12-*"}}},
	}))(t).Images
	if len(images) != 1 {
		t.Fatalf("Debian images = %+v", images)
	}
	template := checked(c.CreateLaunchTemplate(ctx, &ec2.CreateLaunchTemplateInput{
		LaunchTemplateName: aws.String("template-ebs"),
		LaunchTemplateData: &types.RequestLaunchTemplateData{
			ImageId: images[0].ImageId, InstanceType: types.InstanceTypeT3Micro,
		},
	}))(t).LaunchTemplate
	version := checked(c.CreateLaunchTemplateVersion(ctx, &ec2.CreateLaunchTemplateVersionInput{
		LaunchTemplateId: template.LaunchTemplateId, SourceVersion: aws.String("$Default"),
		LaunchTemplateData: &types.RequestLaunchTemplateData{InstanceType: types.InstanceTypeT3Small},
	}))(t).LaunchTemplateVersion
	if aws.ToInt64(version.VersionNumber) != 2 || aws.ToString(version.LaunchTemplateData.ImageId) != aws.ToString(images[0].ImageId) {
		t.Fatalf("version = %+v", version)
	}
	launch := &ec2.RunInstancesInput{
		LaunchTemplate: &types.LaunchTemplateSpecification{LaunchTemplateId: template.LaunchTemplateId, Version: aws.String("$Latest")},
		MinCount:       aws.Int32(2), MaxCount: aws.Int32(2), ClientToken: aws.String("ebs-example"),
	}
	run := checked(c.RunInstances(ctx, launch))(t)
	again := checked(c.RunInstances(ctx, launch))(t)
	if len(run.Instances) != 2 || aws.ToString(run.ReservationId) != aws.ToString(again.ReservationId) {
		t.Fatalf("launch = %+v, retry = %+v", run, again)
	}
	launch.MaxCount = aws.Int32(3)
	_, err := c.RunInstances(ctx, launch)
	code(t, err, "IdempotentParameterMismatch")
	v := run.Instances[0]
	if v.InstanceType != types.InstanceTypeT3Small || aws.ToString(v.PrivateIpAddress) == aws.ToString(run.Instances[1].PrivateIpAddress) {
		t.Fatalf("launched instances = %+v", run.Instances)
	}
	e.advance(time.Second)
	volume := checked(c.CreateVolume(ctx, &ec2.CreateVolumeInput{AvailabilityZone: v.Placement.AvailabilityZone,
		Size: aws.Int32(12), VolumeType: types.VolumeTypeGp3,
	}))(t)
	attachment := checked(c.AttachVolume(ctx, &ec2.AttachVolumeInput{VolumeId: volume.VolumeId, InstanceId: v.InstanceId, Device: aws.String("/dev/sdf")}))(t)
	if attachment.State != types.VolumeAttachmentStateAttached {
		t.Fatalf("attachment = %+v", attachment)
	}
	_, err = c.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: volume.VolumeId})
	code(t, err, "VolumeInUse")
	snapshot := checked(c.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: volume.VolumeId}))(t)
	if aws.ToInt32(snapshot.VolumeSize) != 12 || snapshot.State != types.SnapshotStateCompleted {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	checked(c.DetachVolume(ctx, &ec2.DetachVolumeInput{VolumeId: volume.VolumeId}))(t)
	checked(c.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: volume.VolumeId}))(t)
	restored := checked(c.CreateVolume(ctx, &ec2.CreateVolumeInput{SnapshotId: snapshot.SnapshotId, AvailabilityZone: v.Placement.AvailabilityZone}))(t)
	if aws.ToInt32(restored.Size) != 12 || aws.ToString(restored.SnapshotId) != aws.ToString(snapshot.SnapshotId) {
		t.Fatalf("restored volume = %+v", restored)
	}
}

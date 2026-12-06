package stack_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/identitystore"
	idtypes "github.com/aws/aws-sdk-go-v2/service/identitystore/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	"github.com/aws/aws-sdk-go-v2/service/ssoadmin"
	adminTypes "github.com/aws/aws-sdk-go-v2/service/ssoadmin/types"
	"github.com/aws/aws-sdk-go-v2/service/ssooidc"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

func TestIdentityCenterAssignmentCredentials(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	org, _, _ := createOrganization(t, e)
	const member = "111111111111"
	memberConfig := inviteAccount(t, e, org, member)
	root := e.edge.Config()
	admin := ssoadmin.NewFromConfig(root, func(o *ssoadmin.Options) { o.HTTPSignerV4 = e.signer })
	directory := identitystore.NewFromConfig(root, func(o *identitystore.Options) { o.HTTPSignerV4 = e.signer })
	instances := mustOK[*ssoadmin.ListInstancesOutput](t)(admin.ListInstances(ctx, &ssoadmin.ListInstancesInput{})).Instances
	if len(instances) != 1 {
		t.Fatalf("instances = %+v", instances)
	}
	instance, store := instances[0].InstanceArn, instances[0].IdentityStoreId
	user := mustOK[*identitystore.CreateUserOutput](t)(directory.CreateUser(ctx, &identitystore.CreateUserInput{
		IdentityStoreId: store, UserName: aws.String("developer"), DisplayName: aws.String("Developer"),
	})).UserId
	group := mustOK[*identitystore.CreateGroupOutput](t)(directory.CreateGroup(ctx, &identitystore.CreateGroupInput{
		IdentityStoreId: store, DisplayName: aws.String("Developers"),
	})).GroupId
	membership := mustOK[*identitystore.CreateGroupMembershipOutput](t)(directory.CreateGroupMembership(ctx, &identitystore.CreateGroupMembershipInput{
		IdentityStoreId: store, GroupId: group, MemberId: &idtypes.MemberIdMemberUserId{Value: aws.ToString(user)},
	})).MembershipId
	ps := mustOK[*ssoadmin.CreatePermissionSetOutput](t)(admin.CreatePermissionSet(ctx, &ssoadmin.CreatePermissionSetInput{
		InstanceArn: instance, Name: aws.String("Developer"), SessionDuration: aws.String("PT2H"),
	})).PermissionSet.PermissionSetArn
	const policy = "arn:aws:iam::aws:policy/AdministratorAccess"
	mustOK[*ssoadmin.AttachManagedPolicyToPermissionSetOutput](t)(admin.AttachManagedPolicyToPermissionSet(ctx, &ssoadmin.AttachManagedPolicyToPermissionSetInput{
		InstanceArn: instance, PermissionSetArn: ps, ManagedPolicyArn: aws.String(policy),
	}))
	mustOK[*ssoadmin.PutPermissionsBoundaryToPermissionSetOutput](t)(admin.PutPermissionsBoundaryToPermissionSet(ctx, &ssoadmin.PutPermissionsBoundaryToPermissionSetInput{
		InstanceArn: instance, PermissionSetArn: ps, PermissionsBoundary: &adminTypes.PermissionsBoundary{ManagedPolicyArn: aws.String(policy)},
	}))
	mustOK[*ssoadmin.PutInlinePolicyToPermissionSetOutput](t)(admin.PutInlinePolicyToPermissionSet(ctx, &ssoadmin.PutInlinePolicyToPermissionSetInput{
		InstanceArn: instance, PermissionSetArn: ps,
		InlinePolicy: aws.String(`{"Version":"2012-10-17","Statement":{"Effect":"Deny","Action":"s3:CreateBucket","Resource":"*"}}`),
	}))
	assignment := mustOK[*ssoadmin.CreateAccountAssignmentOutput](t)(admin.CreateAccountAssignment(ctx, &ssoadmin.CreateAccountAssignmentInput{
		InstanceArn: instance, PermissionSetArn: ps, TargetId: aws.String(member), TargetType: adminTypes.TargetTypeAwsAccount,
		PrincipalId: group, PrincipalType: adminTypes.PrincipalTypeGroup,
	})).AccountAssignmentCreationStatus
	status := mustOK[*ssoadmin.DescribeAccountAssignmentCreationStatusOutput](t)(admin.DescribeAccountAssignmentCreationStatus(ctx,
		&ssoadmin.DescribeAccountAssignmentCreationStatusInput{InstanceArn: instance, AccountAssignmentCreationRequestId: assignment.RequestId})).AccountAssignmentCreationStatus
	if status.Status != adminTypes.StatusValuesSucceeded {
		t.Fatalf("assignment status = %+v", status)
	}
	oidc := ssooidc.NewFromConfig(root)
	registration := mustOK[*ssooidc.RegisterClientOutput](t)(oidc.RegisterClient(ctx, &ssooidc.RegisterClientInput{
		ClientName: aws.String("aws-local test"), ClientType: aws.String("public"),
	}))
	device := mustOK[*ssooidc.StartDeviceAuthorizationOutput](t)(oidc.StartDeviceAuthorization(ctx, &ssooidc.StartDeviceAuthorizationInput{
		ClientId: registration.ClientId, ClientSecret: registration.ClientSecret, StartUrl: aws.String(e.edge.URL + "/aws-local/sso/start?user=developer"),
	}))
	token := mustOK[*ssooidc.CreateTokenOutput](t)(oidc.CreateToken(ctx, &ssooidc.CreateTokenInput{
		ClientId: registration.ClientId, ClientSecret: registration.ClientSecret, DeviceCode: device.DeviceCode,
		GrantType: aws.String("urn:ietf:params:oauth:grant-type:device_code"),
	})).AccessToken
	portal := sso.NewFromConfig(root)
	getRole := &sso.GetRoleCredentialsInput{AccessToken: token, AccountId: aws.String(member), RoleName: aws.String("Developer")}
	role := mustOK[*sso.GetRoleCredentialsOutput](t)(portal.GetRoleCredentials(ctx, getRole)).RoleCredentials
	if role.Expiration != e.clock.Now().Add(2*time.Hour).UnixMilli() {
		t.Fatalf("expiration = %d", role.Expiration)
	}
	session := e.edge.ConfigAs(aws.ToString(role.AccessKeyId), aws.ToString(role.SecretAccessKey), aws.ToString(role.SessionToken))
	who := mustOK[*sts.GetCallerIdentityOutput](t)(e.sts(session).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}))
	if aws.ToString(who.Account) != member || !strings.Contains(aws.ToString(who.Arn), ":assumed-role/AWSReservedSSO_Developer_") {
		t.Fatalf("caller = %+v", who)
	}
	mustOK[*s3.ListBucketsOutput](t)(e.s3(session).ListBuckets(ctx, &s3.ListBucketsInput{}))
	_, err := e.s3(session).CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("sso-denied")})
	wantAPI(t, err, "AccessDenied", "")
	mustOK[*identitystore.DeleteGroupMembershipOutput](t)(directory.DeleteGroupMembership(ctx, &identitystore.DeleteGroupMembershipInput{
		IdentityStoreId: store, MembershipId: membership,
	}))
	_, err = portal.GetRoleCredentials(ctx, getRole)
	wantAPI(t, err, "ForbiddenException", "")
	mustOK[*ssoadmin.DeleteAccountAssignmentOutput](t)(admin.DeleteAccountAssignment(ctx, &ssoadmin.DeleteAccountAssignmentInput{
		InstanceArn: instance, PermissionSetArn: ps, TargetId: aws.String(member), TargetType: adminTypes.TargetTypeAwsAccount,
		PrincipalId: group, PrincipalType: adminTypes.PrincipalTypeGroup,
	}))
	roles := e.iam(memberConfig)
	deleted := strings.Split(aws.ToString(who.Arn), "/")[1]
	_, err = roles.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(deleted)})
	wantAPI(t, err, "NoSuchEntity", "")
}

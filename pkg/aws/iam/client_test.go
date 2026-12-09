package iam_test

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsiam "github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	awssts "github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
const allowS3 = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}`

func start(t *testing.T) (*awstest.Stack, *awsiam.Client) {
	t.Helper()
	st := awstest.New(t)
	now := func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	svc := iam.Open(st.StateDir, st.Creds, now)
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("iam", svc.Handler())
	st.Edge.Handle("sts", sts.New(st.Creds, svc.RoleID, now).Handler())
	return st, awsiam.NewFromConfig(st.Config())
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func TestRoleLifecycle(t *testing.T) {
	_, c := start(t)
	ctx := context.Background()
	created, err := c.CreateRole(ctx, &awsiam.CreateRoleInput{
		RoleName: aws.String("app"), Path: aws.String("/svc/"), AssumeRolePolicyDocument: aws.String(trust),
		Description: aws.String("runs the app"), Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(created.Role.Arn); got != "arn:aws:iam::000000000000:role/svc/app" {
		t.Errorf("arn = %s", got)
	}
	if _, err := c.CreateRole(ctx, &awsiam.CreateRoleInput{RoleName: aws.String("APP"), AssumeRolePolicyDocument: aws.String(trust)}); code(err) != "EntityAlreadyExists" {
		t.Errorf("duplicate name in another case: %v, want EntityAlreadyExists", err)
	}

	got, err := c.GetRole(ctx, &awsiam.GetRoleInput{RoleName: aws.String("app")})
	if err != nil {
		t.Fatal(err)
	}
	if raw := aws.ToString(got.Role.AssumeRolePolicyDocument); raw[:3] != "%7B" {
		t.Errorf("trust policy isn't percent-encoded, as IAM sends it: %s", raw)
	}
	doc, err := url.QueryUnescape(aws.ToString(got.Role.AssumeRolePolicyDocument))
	if err != nil || doc != trust {
		t.Errorf("trust policy came back as %q (%v)", doc, err)
	}
	if aws.ToInt32(got.Role.MaxSessionDuration) != 3600 || len(got.Role.Tags) != 1 {
		t.Errorf("role = %+v", got.Role)
	}

	pol, err := c.CreatePolicy(ctx, &awsiam.CreatePolicyInput{PolicyName: aws.String("s3"), PolicyDocument: aws.String(allowS3)})
	if err != nil {
		t.Fatal(err)
	}
	for _, arn := range []string{aws.ToString(pol.Policy.Arn), "arn:aws:iam::aws:policy/ReadOnlyAccess"} {
		if _, err := c.AttachRolePolicy(ctx, &awsiam.AttachRolePolicyInput{RoleName: aws.String("app"), PolicyArn: aws.String(arn)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.AttachRolePolicy(ctx, &awsiam.AttachRolePolicyInput{RoleName: aws.String("app"), PolicyArn: aws.String("arn:aws:iam::000000000000:policy/missing")}); code(err) != "NoSuchEntity" {
		t.Errorf("attach a missing policy: %v", err)
	}
	if _, err := c.PutRolePolicy(ctx, &awsiam.PutRolePolicyInput{RoleName: aws.String("app"), PolicyName: aws.String("inline"), PolicyDocument: aws.String(allowS3)}); err != nil {
		t.Fatal(err)
	}
	attached, err := c.ListAttachedRolePolicies(ctx, &awsiam.ListAttachedRolePoliciesInput{RoleName: aws.String("app")})
	if err != nil || len(attached.AttachedPolicies) != 2 {
		t.Fatalf("attached = %+v, %v", attached, err)
	}
	gp, err := c.GetPolicy(ctx, &awsiam.GetPolicyInput{PolicyArn: pol.Policy.Arn})
	if err != nil || aws.ToInt32(gp.Policy.AttachmentCount) != 1 {
		t.Errorf("policy attachment count = %v, %v", gp, err)
	}

	if _, err := c.DeleteRole(ctx, &awsiam.DeleteRoleInput{RoleName: aws.String("app")}); code(err) != "DeleteConflict" {
		t.Errorf("delete a role with policies: %v, want DeleteConflict", err)
	}
	if _, err := c.DeletePolicy(ctx, &awsiam.DeletePolicyInput{PolicyArn: pol.Policy.Arn}); code(err) != "DeleteConflict" {
		t.Errorf("delete an attached policy: %v, want DeleteConflict", err)
	}
	for _, arn := range []string{aws.ToString(pol.Policy.Arn), "arn:aws:iam::aws:policy/ReadOnlyAccess"} {
		if _, err := c.DetachRolePolicy(ctx, &awsiam.DetachRolePolicyInput{RoleName: aws.String("app"), PolicyArn: aws.String(arn)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DeleteRolePolicy(ctx, &awsiam.DeleteRolePolicyInput{RoleName: aws.String("app"), PolicyName: aws.String("inline")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteRole(ctx, &awsiam.DeleteRoleInput{RoleName: aws.String("app")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetRole(ctx, &awsiam.GetRoleInput{RoleName: aws.String("app")}); code(err) != "NoSuchEntity" {
		t.Errorf("get a deleted role: %v", err)
	}
}

func TestPolicyVersions(t *testing.T) {
	_, c := start(t)
	ctx := context.Background()
	pol, err := c.CreatePolicy(ctx, &awsiam.CreatePolicyInput{PolicyName: aws.String("p"), PolicyDocument: aws.String(allowS3)})
	if err != nil {
		t.Fatal(err)
	}
	v2 := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"*","Resource":"*"}]}`
	nv, err := c.CreatePolicyVersion(ctx, &awsiam.CreatePolicyVersionInput{PolicyArn: pol.Policy.Arn, PolicyDocument: aws.String(v2), SetAsDefault: true})
	if err != nil || aws.ToString(nv.PolicyVersion.VersionId) != "v2" || !nv.PolicyVersion.IsDefaultVersion {
		t.Fatalf("new version = %+v, %v", nv, err)
	}
	gv, err := c.GetPolicyVersion(ctx, &awsiam.GetPolicyVersionInput{PolicyArn: pol.Policy.Arn, VersionId: aws.String("v2")})
	if err != nil {
		t.Fatal(err)
	}
	if doc, _ := url.QueryUnescape(aws.ToString(gv.PolicyVersion.Document)); doc != v2 {
		t.Errorf("v2 document = %s", doc)
	}
	if _, err := c.DeletePolicy(ctx, &awsiam.DeletePolicyInput{PolicyArn: pol.Policy.Arn}); code(err) != "DeleteConflict" {
		t.Errorf("delete with versions: %v, want DeleteConflict", err)
	}
	if _, err := c.DeletePolicyVersion(ctx, &awsiam.DeletePolicyVersionInput{PolicyArn: pol.Policy.Arn, VersionId: aws.String("v2")}); code(err) != "DeleteConflict" {
		t.Errorf("delete the default version: %v, want DeleteConflict", err)
	}
	if _, err := c.DeletePolicyVersion(ctx, &awsiam.DeletePolicyVersionInput{PolicyArn: pol.Policy.Arn, VersionId: aws.String("v1")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeletePolicy(ctx, &awsiam.DeletePolicyInput{PolicyArn: pol.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
}

func TestAccessKeyActsAsTheUser(t *testing.T) {
	st, c := start(t)
	ctx := context.Background()
	if _, err := c.CreateUser(ctx, &awsiam.CreateUserInput{UserName: aws.String("ci")}); err != nil {
		t.Fatal(err)
	}
	key, err := c.CreateAccessKey(ctx, &awsiam.CreateAccessKeyInput{UserName: aws.String("ci")})
	if err != nil {
		t.Fatal(err)
	}
	k := key.AccessKey
	as := awssts.NewFromConfig(st.ConfigAs(*k.AccessKeyId, *k.SecretAccessKey, ""))
	id, err := as.GetCallerIdentity(ctx, &awssts.GetCallerIdentityInput{})
	if err != nil || aws.ToString(id.Arn) != "arn:aws:iam::000000000000:user/ci" {
		t.Fatalf("identity = %+v, %v", id, err)
	}
	// A user's own GetUser, without a name, is the user.
	me, err := awsiam.NewFromConfig(st.ConfigAs(*k.AccessKeyId, *k.SecretAccessKey, "")).GetUser(ctx, &awsiam.GetUserInput{})
	if err != nil || aws.ToString(me.User.UserName) != "ci" {
		t.Errorf("GetUser as the user = %+v, %v", me, err)
	}

	if _, err := c.DeleteUser(ctx, &awsiam.DeleteUserInput{UserName: aws.String("ci")}); code(err) != "DeleteConflict" {
		t.Errorf("delete a user with keys: %v, want DeleteConflict", err)
	}
	if _, err := c.UpdateUser(ctx, &awsiam.UpdateUserInput{UserName: aws.String("ci"), NewUserName: aws.String("CI")}); err != nil {
		t.Fatalf("rename to another case: %v", err)
	}
	id, err = as.GetCallerIdentity(ctx, &awssts.GetCallerIdentityInput{})
	if err != nil || aws.ToString(id.Arn) != "arn:aws:iam::000000000000:user/CI" {
		t.Errorf("identity after rename = %+v, %v", id, err)
	}
	if _, err := c.DeleteAccessKey(ctx, &awsiam.DeleteAccessKeyInput{UserName: aws.String("CI"), AccessKeyId: k.AccessKeyId}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteUser(ctx, &awsiam.DeleteUserInput{UserName: aws.String("CI")}); err != nil {
		t.Fatal(err)
	}
}

func TestAssumeRoleUsesTheRoleID(t *testing.T) {
	st, c := start(t)
	ctx := context.Background()
	r, err := c.CreateRole(ctx, &awsiam.CreateRoleInput{RoleName: aws.String("deploy"), AssumeRolePolicyDocument: aws.String(trust)})
	if err != nil {
		t.Fatal(err)
	}
	out, err := awssts.NewFromConfig(st.Config()).AssumeRole(ctx, &awssts.AssumeRoleInput{RoleArn: r.Role.Arn, RoleSessionName: aws.String("s1")})
	if err != nil {
		t.Fatal(err)
	}
	if want := aws.ToString(r.Role.RoleId) + ":s1"; aws.ToString(out.AssumedRoleUser.AssumedRoleId) != want {
		t.Errorf("assumed role id = %s, want %s", aws.ToString(out.AssumedRoleUser.AssumedRoleId), want)
	}
}

func TestGroupsAndProfiles(t *testing.T) {
	_, c := start(t)
	ctx := context.Background()
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.CreateUser(ctx, &awsiam.CreateUserInput{UserName: aws.String("ana")}))
	must(c.CreateGroup(ctx, &awsiam.CreateGroupInput{GroupName: aws.String("devs")}))
	must(c.AddUserToGroup(ctx, &awsiam.AddUserToGroupInput{GroupName: aws.String("devs"), UserName: aws.String("ana")}))
	g, err := c.GetGroup(ctx, &awsiam.GetGroupInput{GroupName: aws.String("devs")})
	if err != nil || len(g.Users) != 1 || aws.ToString(g.Users[0].UserName) != "ana" {
		t.Errorf("group = %+v, %v", g, err)
	}
	if _, err := c.DeleteGroup(ctx, &awsiam.DeleteGroupInput{GroupName: aws.String("devs")}); code(err) != "DeleteConflict" {
		t.Errorf("delete a group with users: %v", err)
	}

	must(c.CreateRole(ctx, &awsiam.CreateRoleInput{RoleName: aws.String("ec2"), AssumeRolePolicyDocument: aws.String(trust)}))
	must(c.CreateInstanceProfile(ctx, &awsiam.CreateInstanceProfileInput{InstanceProfileName: aws.String("web")}))
	must(c.AddRoleToInstanceProfile(ctx, &awsiam.AddRoleToInstanceProfileInput{InstanceProfileName: aws.String("web"), RoleName: aws.String("ec2")}))
	p, err := c.GetInstanceProfile(ctx, &awsiam.GetInstanceProfileInput{InstanceProfileName: aws.String("web")})
	if err != nil || len(p.InstanceProfile.Roles) != 1 {
		t.Errorf("profile = %+v, %v", p, err)
	}
	if _, err := c.DeleteRole(ctx, &awsiam.DeleteRoleInput{RoleName: aws.String("ec2")}); code(err) != "DeleteConflict" {
		t.Errorf("delete a role in a profile: %v", err)
	}
	forRole, err := c.ListInstanceProfilesForRole(ctx, &awsiam.ListInstanceProfilesForRoleInput{RoleName: aws.String("ec2")})
	if err != nil || len(forRole.InstanceProfiles) != 1 {
		t.Errorf("profiles for role = %+v, %v", forRole, err)
	}
}

func TestListRolesPages(t *testing.T) {
	_, c := start(t)
	ctx := context.Background()
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		if _, err := c.CreateRole(ctx, &awsiam.CreateRoleInput{RoleName: aws.String(n), AssumeRolePolicyDocument: aws.String(trust)}); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	pages := awsiam.NewListRolesPaginator(c, &awsiam.ListRolesInput{MaxItems: aws.Int32(2)})
	for pages.HasMorePages() {
		out, err := pages.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range out.Roles {
			names = append(names, aws.ToString(r.RoleName))
		}
	}
	if len(names) != 5 || names[0] != "a" || names[4] != "e" {
		t.Errorf("paged roles = %v", names)
	}
}

func TestOIDCProvider(t *testing.T) {
	_, c := start(t)
	ctx := context.Background()
	out, err := c.CreateOpenIDConnectProvider(ctx, &awsiam.CreateOpenIDConnectProviderInput{
		Url: aws.String("https://token.actions.githubusercontent.com"), ClientIDList: []string{"sts.amazonaws.com"},
		ThumbprintList: []string{"6938fd4d98bab03faadb97b34396831e3780aea1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.OpenIDConnectProviderArn) != "arn:aws:iam::000000000000:oidc-provider/token.actions.githubusercontent.com" {
		t.Errorf("arn = %s", aws.ToString(out.OpenIDConnectProviderArn))
	}
	got, err := c.GetOpenIDConnectProvider(ctx, &awsiam.GetOpenIDConnectProviderInput{OpenIDConnectProviderArn: out.OpenIDConnectProviderArn})
	if err != nil || aws.ToString(got.Url) != "token.actions.githubusercontent.com" || len(got.ClientIDList) != 1 {
		t.Errorf("provider = %+v, %v", got, err)
	}
}

package stack_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	accountapi "github.com/aws/aws-sdk-go-v2/service/account"
	accounttypes "github.com/aws/aws-sdk-go-v2/service/account/types"
	iam "github.com/aws/aws-sdk-go-v2/service/iam"
	org "github.com/aws/aws-sdk-go-v2/service/organizations"
	orgtypes "github.com/aws/aws-sdk-go-v2/service/organizations/types"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	sts "github.com/aws/aws-sdk-go-v2/service/sts"
)

func (e iamTest) organizations(cfg aws.Config) *org.Client {
	return org.NewFromConfig(cfg, func(o *org.Options) { o.HTTPSignerV4 = e.signer })
}

func createOrganization(t *testing.T, e iamTest) (*org.Client, *orgtypes.Organization, *orgtypes.Root) {
	t.Helper()
	c := e.organizations(e.edge.Config())
	o := mustOK[*org.CreateOrganizationOutput](t)(c.CreateOrganization(t.Context(), &org.CreateOrganizationInput{})).Organization
	r := mustOK[*org.ListRootsOutput](t)(c.ListRoots(t.Context(), &org.ListRootsInput{})).Roots
	if len(r) != 1 || o.FeatureSet != orgtypes.OrganizationFeatureSetAll {
		t.Fatalf("organization = %+v, roots = %+v", o, r)
	}
	return c, o, &r[0]
}

func inviteAccount(t *testing.T, e iamTest, c *org.Client, id string) aws.Config {
	t.Helper()
	h := mustOK[*org.InviteAccountToOrganizationOutput](t)(c.InviteAccountToOrganization(t.Context(),
		&org.InviteAccountToOrganizationInput{Target: &orgtypes.HandshakeParty{Id: aws.String(id), Type: orgtypes.HandshakePartyTypeAccount}})).Handshake
	cfg := e.edge.ConfigAs(id, "test", "")
	mustOK[*org.AcceptHandshakeOutput](t)(e.organizations(cfg).AcceptHandshake(t.Context(), &org.AcceptHandshakeInput{HandshakeId: h.Id}))
	return cfg
}

func TestOrganizationSCPEnforcement(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	c, _, root := createOrganization(t, e)
	ou := mustOK[*org.CreateOrganizationalUnitOutput](t)(c.CreateOrganizationalUnit(ctx, &org.CreateOrganizationalUnitInput{
		ParentId: root.Id, Name: aws.String("Workloads"),
	})).OrganizationalUnit
	member := inviteAccount(t, e, c, "111111111111")
	mustOK[*org.MoveAccountOutput](t)(c.MoveAccount(ctx, &org.MoveAccountInput{
		AccountId: aws.String("111111111111"), SourceParentId: root.Id, DestinationParentId: ou.Id,
	}))
	p := mustOK[*org.CreatePolicyOutput](t)(c.CreatePolicy(ctx, &org.CreatePolicyInput{
		Name: aws.String("ProtectBuckets"), Description: aws.String("Protect workloads"),
		Type:    orgtypes.PolicyTypeServiceControlPolicy,
		Content: aws.String(`{"Version":"2012-10-17","Statement":{"Effect":"Deny","Action":"s3:DeleteBucket","Resource":"*"}}`),
	})).Policy.PolicySummary
	mustOK[*org.AttachPolicyOutput](t)(c.AttachPolicy(ctx, &org.AttachPolicyInput{PolicyId: p.Id, TargetId: ou.Id}))
	admin := e.iam(member)
	name := aws.String("alice")
	mustOK[*iam.CreateUserOutput](t)(admin.CreateUser(ctx, &iam.CreateUserInput{UserName: name}))
	mustOK[*iam.AttachUserPolicyOutput](t)(admin.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{UserName: name, PolicyArn: aws.String("arn:aws:iam::aws:policy/AdministratorAccess")}))
	key := mustOK[*iam.CreateAccessKeyOutput](t)(admin.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: name})).AccessKey
	s := e.s3(e.edge.ConfigAs(aws.ToString(key.AccessKeyId), aws.ToString(key.SecretAccessKey), ""))
	bucket := aws.String("organization-protected")
	mustOK[*s3.CreateBucketOutput](t)(s.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	_, err := s.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: bucket})
	wantAPI(t, err, "AccessDenied", "")
	if !strings.Contains(err.Error(), "explicit deny in a service control policy") {
		t.Fatal(err)
	}
	mustOK[*org.DetachPolicyOutput](t)(c.DetachPolicy(ctx, &org.DetachPolicyInput{PolicyId: p.Id, TargetId: ou.Id}))
	mustOK[*s3.DeleteBucketOutput](t)(s.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: bucket}))
}

func TestOrganizationCreateAccountAndAssumeRole(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	c, _, _ := createOrganization(t, e)
	pending := mustOK[*org.CreateAccountOutput](t)(c.CreateAccount(ctx, &org.CreateAccountInput{
		Email: aws.String("development@example.test"), AccountName: aws.String("Development"),
	})).CreateAccountStatus
	query := &org.DescribeCreateAccountStatusInput{CreateAccountRequestId: pending.Id}
	before := mustOK[*org.DescribeCreateAccountStatusOutput](t)(c.DescribeCreateAccountStatus(ctx, query)).CreateAccountStatus
	if pending.State != orgtypes.CreateAccountStateInProgress || before.State != pending.State || before.AccountId != nil {
		t.Fatalf("unexpected pending status: %+v", before)
	}
	e.clock.Advance(time.Second)
	e.stack.Tick(ctx)
	done := mustOK[*org.DescribeCreateAccountStatusOutput](t)(c.DescribeCreateAccountStatus(ctx, query)).CreateAccountStatus
	if done.State != orgtypes.CreateAccountStateSucceeded || len(aws.ToString(done.AccountId)) != 12 {
		t.Fatalf("unexpected status: %+v", done)
	}
	role := fmt.Sprintf("arn:aws:iam::%s:role/OrganizationAccountAccessRole", aws.ToString(done.AccountId))
	session := mustOK[*sts.AssumeRoleOutput](t)(e.sts(e.edge.Config()).AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn: aws.String(role), RoleSessionName: aws.String("organization"),
	})).Credentials
	cfg := e.edge.ConfigAs(aws.ToString(session.AccessKeyId), aws.ToString(session.SecretAccessKey), aws.ToString(session.SessionToken))
	identity := mustOK[*sts.GetCallerIdentityOutput](t)(e.sts(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}))
	if aws.ToString(identity.Account) != aws.ToString(done.AccountId) {
		t.Fatalf("assumed role account = %v", identity.Account)
	}
	mustOK[*s3.ListBucketsOutput](t)(e.s3(cfg).ListBuckets(ctx, &s3.ListBucketsInput{}))
}

func TestOrganizationBucketPolicyAndRCP(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	c, o, root := createOrganization(t, e)
	const owner = "111111111111"
	const member = "222222222222"
	ownerConfig := inviteAccount(t, e, c, owner)
	memberConfig := inviteAccount(t, e, c, member)
	ownerS3 := e.s3(ownerConfig)
	memberS3 := e.s3(memberConfig)
	externalS3 := e.s3(e.edge.ConfigAs("333333333333", "test", ""))
	bucket := aws.String("organization-shared")
	mustOK[*s3.CreateBucketOutput](t)(ownerS3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	putPolicy := func(condition string) {
		doc := fmt.Sprintf(`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":"*","Action":"s3:ListBucket","Resource":"arn:aws:s3:::%s"%s}}`, *bucket, condition)
		mustOK[*s3.PutBucketPolicyOutput](t)(ownerS3.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: bucket, Policy: aws.String(doc)}))
	}
	putPolicy(fmt.Sprintf(`,"Condition":{"StringEquals":{"aws:PrincipalOrgID":"%[1]s","aws:ResourceOrgID":"%[1]s","aws:ResourceAccount":"%[2]s","aws:PrincipalAccount":"%[3]s"},"ForAnyValue:StringLike":{"aws:PrincipalOrgPaths":"%[1]s/%[4]s/*","aws:ResourceOrgPaths":"%[1]s/%[4]s/*"}}`, *o.Id, owner, member, *root.Id))
	list := &s3.ListObjectsV2Input{Bucket: bucket}
	mustOK[*s3.ListObjectsV2Output](t)(memberS3.ListObjectsV2(ctx, list))
	_, err := externalS3.ListObjectsV2(ctx, list)
	wantAPI(t, err, "AccessDenied", "")
	putPolicy("")
	mustOK[*s3.ListObjectsV2Output](t)(externalS3.ListObjectsV2(ctx, list))
	mustOK[*org.EnablePolicyTypeOutput](t)(c.EnablePolicyType(ctx, &org.EnablePolicyTypeInput{RootId: root.Id, PolicyType: orgtypes.PolicyTypeResourceControlPolicy}))
	p := mustOK[*org.CreatePolicyOutput](t)(c.CreatePolicy(ctx, &org.CreatePolicyInput{Name: aws.String("OrgReadsOnly"),
		Description: aws.String("Keep reads inside the organization"), Type: orgtypes.PolicyTypeResourceControlPolicy,
		Content: aws.String(fmt.Sprintf(`{"Version":"2012-10-17","Statement":{"Effect":"Deny","Principal":"*","Action":"s3:ListBucket","Resource":"*","Condition":{"StringNotEquals":{"aws:PrincipalOrgID":"%s"}}}}`, *o.Id)),
	})).Policy.PolicySummary
	mustOK[*org.AttachPolicyOutput](t)(c.AttachPolicy(ctx, &org.AttachPolicyInput{PolicyId: p.Id, TargetId: aws.String(owner)}))
	mustOK[*s3.ListObjectsV2Output](t)(memberS3.ListObjectsV2(ctx, list))
	_, err = externalS3.ListObjectsV2(ctx, list)
	wantAPI(t, err, "AccessDenied", "")
	if !strings.Contains(err.Error(), "explicit deny in a resource control policy") {
		t.Fatal(err)
	}
}

func TestOrganizationAlternateContacts(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	c, _, _ := createOrganization(t, e)
	const member = "111111111111"
	cfg := inviteAccount(t, e, c, member)
	ctx := t.Context()
	mustOK[*org.EnableAWSServiceAccessOutput](t)(c.EnableAWSServiceAccess(ctx, &org.EnableAWSServiceAccessInput{ServicePrincipal: aws.String("account.amazonaws.com")}))
	admin := accountapi.NewFromConfig(e.edge.Config(), func(o *accountapi.Options) { o.HTTPSignerV4 = e.signer })
	mustOK[*accountapi.PutAlternateContactOutput](t)(admin.PutAlternateContact(ctx, &accountapi.PutAlternateContactInput{
		AccountId: aws.String(member), AlternateContactType: accounttypes.AlternateContactTypeSecurity,
		Name: aws.String("Alice"), Title: aws.String("Engineer"), PhoneNumber: aws.String("+15555550100"), EmailAddress: aws.String("alice@example.test"),
	}))
	client := accountapi.NewFromConfig(cfg, func(o *accountapi.Options) { o.HTTPSignerV4 = e.signer })
	query := &accountapi.GetAlternateContactInput{AlternateContactType: accounttypes.AlternateContactTypeSecurity}
	result := mustOK[*accountapi.GetAlternateContactOutput](t)(client.GetAlternateContact(ctx, query)).AlternateContact
	if aws.ToString(result.Name) != "Alice" {
		t.Fatalf("alternate contact = %+v", result)
	}
	mustOK[*accountapi.DeleteAlternateContactOutput](t)(client.DeleteAlternateContact(ctx, &accountapi.DeleteAlternateContactInput{AlternateContactType: accounttypes.AlternateContactTypeSecurity}))
	_, err := client.GetAlternateContact(ctx, query)
	wantAPI(t, err, "ResourceNotFoundException", "")
}

func TestOrganizationEffectiveTagPolicy(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	client, _, root := createOrganization(t, e)
	const member = "111111111111"
	memberConfig := inviteAccount(t, e, client, member)
	mustOK[*org.EnablePolicyTypeOutput](t)(client.EnablePolicyType(ctx, &org.EnablePolicyTypeInput{
		RootId: root.Id, PolicyType: orgtypes.PolicyTypeTagPolicy,
	}))
	createAndAttach := func(name, target, document string) {
		p := mustOK[*org.CreatePolicyOutput](t)(client.CreatePolicy(ctx, &org.CreatePolicyInput{
			Name: aws.String(name), Description: aws.String(name), Type: orgtypes.PolicyTypeTagPolicy, Content: aws.String(document),
		})).Policy.PolicySummary
		mustOK[*org.AttachPolicyOutput](t)(client.AttachPolicy(ctx, &org.AttachPolicyInput{
			PolicyId: p.Id, TargetId: aws.String(target),
		}))
	}
	createAndAttach("OrganizationTags", *root.Id, `{"tags":{"team":{"tag_key":{"@@assign":"Team","@@operators_allowed_for_child_policies":["@@none"]},"tag_value":{"@@assign":["Platform","Operations"]}}}}`)
	createAndAttach("WorkloadTags", member, `{"tags":{"team":{"tag_key":{"@@assign":"TEAM"},"tag_value":{"@@append":["Development","Platform"],"@@remove":["Operations"]}}}}`)

	e.clock.Advance(time.Minute)
	effective := mustOK[*org.DescribeEffectivePolicyOutput](t)(e.organizations(memberConfig).DescribeEffectivePolicy(ctx,
		&org.DescribeEffectivePolicyInput{PolicyType: orgtypes.EffectivePolicyTypeTagPolicy})).EffectivePolicy
	want := `{"tags":{"team":{"tag_key":"Team","tag_value":["Platform","Development"]}}}`
	if aws.ToString(effective.PolicyContent) != want {
		t.Fatalf("effective policy = %s, want %s", aws.ToString(effective.PolicyContent), want)
	}
	if effective.LastUpdatedTimestamp == nil || !effective.LastUpdatedTimestamp.Equal(e.clock.Now().Add(-time.Minute)) {
		t.Fatalf("effective policy timestamp = %v", effective.LastUpdatedTimestamp)
	}
}

package stack_test

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
)

func TestS3AccessPointPolicies(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	cfg := e.edge.Config()
	storage := e.s3(cfg)
	bucket, key := aws.String("access-point-data"), aws.String("read/me")
	account, name := aws.String("000000000000"), aws.String("read-data")
	mustOK[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: strings.NewReader("through access point")}))
	local := mustOK[*url.URL](t)(url.Parse(e.edge.URL))
	controlCfg := cfg
	controlCfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != *account+"."+local.Host {
			return nil, fmt.Errorf("unexpected S3 Control endpoint: %s", r.URL.Host)
		}
		r = r.Clone(r.Context())
		r.Host, r.URL.Host = r.URL.Host, local.Host
		return http.DefaultClient.Do(r)
	})
	control := s3control.NewFromConfig(controlCfg, func(o *s3control.Options) { o.HTTPSignerV4 = e.signer })
	ap := mustOK[*s3control.CreateAccessPointOutput](t)(control.CreateAccessPoint(ctx, &s3control.CreateAccessPointInput{
		AccountId: account, Name: name, Bucket: bucket,
	}))
	got := mustOK[*s3control.GetAccessPointOutput](t)(control.GetAccessPoint(ctx, &s3control.GetAccessPointInput{AccountId: account, Name: name}))
	if aws.ToString(got.Alias) != "read-data-000000000000-s3alias" || aws.ToString(got.AccessPointArn) != aws.ToString(ap.AccessPointArn) ||
		got.PublicAccessBlockConfiguration == nil || !aws.ToBool(got.PublicAccessBlockConfiguration.BlockPublicPolicy) {
		t.Fatalf("access point configuration = %+v", got)
	}
	list := mustOK[*s3control.ListAccessPointsOutput](t)(control.ListAccessPoints(ctx, &s3control.ListAccessPointsInput{AccountId: account, Bucket: bucket}))
	if len(list.AccessPointList) != 1 || aws.ToString(list.AccessPointList[0].Name) != *name {
		t.Fatalf("access points = %+v", list.AccessPointList)
	}

	public := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":%q}}`, *ap.AccessPointArn+"/object/*")
	_, err := control.PutAccessPointPolicy(ctx, &s3control.PutAccessPointPolicyInput{AccountId: account, Name: name, Policy: &public})
	wantAPI(t, err, "AccessDenied", "")
	allowAP := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"AWS":%q},"Action":"s3:GetObject","Resource":%q}}`, *account, *ap.AccessPointArn+"/object/read/*")
	mustOK[*s3control.PutAccessPointPolicyOutput](t)(control.PutAccessPointPolicy(ctx, &s3control.PutAccessPointPolicyInput{AccountId: account, Name: name, Policy: &allowAP}))
	gotPolicy := mustOK[*s3control.GetAccessPointPolicyOutput](t)(control.GetAccessPointPolicy(ctx, &s3control.GetAccessPointPolicyInput{AccountId: account, Name: name}))
	if aws.ToString(gotPolicy.Policy) != allowAP {
		t.Fatalf("access point policy = %v", gotPolicy.Policy)
	}
	status := mustOK[*s3control.GetAccessPointPolicyStatusOutput](t)(control.GetAccessPointPolicyStatus(ctx, &s3control.GetAccessPointPolicyStatusInput{AccountId: account, Name: name}))
	if status.PolicyStatus == nil || status.PolicyStatus.IsPublic {
		t.Fatalf("private policy status = %+v", status)
	}
	_, err = storage.GetObject(ctx, &s3.GetObjectInput{Bucket: ap.Alias, Key: key})
	wantAPI(t, err, "AccessDenied", "")

	bucketPolicy := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":%q,"Condition":{"StringEquals":{"s3:DataAccessPointAccount":%q}}}}`, "arn:aws:s3:::"+*bucket+"/*", *account)
	mustOK[*s3.PutBucketPolicyOutput](t)(storage.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: bucket, Policy: &bucketPolicy}))

	read := func(client *s3.Client, ref *string) {
		t.Helper()
		out := mustOK[*s3.GetObjectOutput](t)(client.GetObject(ctx, &s3.GetObjectInput{Bucket: ref, Key: key}))
		defer out.Body.Close()
		if body := string(mustOK[[]byte](t)(io.ReadAll(out.Body))); body != "through access point" {
			t.Errorf("read through %s = %q", *ref, body)
		}
	}
	read(storage, ap.Alias)
	_, err = storage.GetObject(ctx, &s3.GetObjectInput{Bucket: ap.Alias, Key: aws.String("private")})
	wantAPI(t, err, "AccessDenied", "")
	cfg.BaseEndpoint = nil
	cfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		// Keep the SDK's signed AWS Host header while dialing only the local edge.
		if r.URL.Host != "read-data-000000000000.s3-accesspoint.us-east-1.amazonaws.com" {
			return nil, fmt.Errorf("unexpected access point endpoint: %s", r.URL.Host)
		}
		r = r.Clone(r.Context())
		r.Host = r.URL.Host
		r.URL.Scheme, r.URL.Host = local.Scheme, local.Host
		return http.DefaultClient.Do(r)
	})
	arnClient := s3.NewFromConfig(cfg, func(o *s3.Options) { o.HTTPSignerV4 = e.signer })
	read(arnClient, ap.AccessPointArn)

	cfg.BaseEndpoint = aws.String(e.edge.URL)
	cfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "read-data-000000000000."+local.Host {
			return nil, fmt.Errorf("unexpected custom access point endpoint: %s", r.URL.Host)
		}
		r = r.Clone(r.Context())
		r.Host, r.URL.Host = r.URL.Host, local.Host
		return http.DefaultClient.Do(r)
	})
	read(s3.NewFromConfig(cfg, func(o *s3.Options) { o.HTTPSignerV4 = e.signer }), ap.AccessPointArn)

	deny := fmt.Sprintf(`{"Statement":[{"Effect":"Allow","Principal":{"AWS":%q},"Action":"s3:GetObject","Resource":%q},{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":%q}]}`, *account, *ap.AccessPointArn+"/object/*", *ap.AccessPointArn+"/object/"+*key)
	mustOK[*s3control.PutAccessPointPolicyOutput](t)(control.PutAccessPointPolicy(ctx, &s3control.PutAccessPointPolicyInput{AccountId: account, Name: name, Policy: &deny}))
	_, err = storage.GetObject(ctx, &s3.GetObjectInput{Bucket: ap.Alias, Key: key})
	wantAPI(t, err, "AccessDenied", "")
	mustOK[*s3control.DeleteAccessPointOutput](t)(control.DeleteAccessPoint(ctx, &s3control.DeleteAccessPointInput{AccountId: account, Name: name}))
}

func TestS3ACLGrantsAndOwnership(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	storage := e.s3(e.edge.Config())
	other := e.s3(e.edge.ConfigAs("111122223333", "test", ""))
	owner := mustOK[*s3.ListBucketsOutput](t)(other.ListBuckets(ctx, &s3.ListBucketsInput{})).Owner
	bucket, key := aws.String("acl-enabled"), aws.String("shared")
	mustOK[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket, ObjectOwnership: s3types.ObjectOwnershipObjectWriter}))
	mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: strings.NewReader("shared")}))
	_, err := other.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
	wantAPI(t, err, "AccessDenied", "")

	grant := aws.String(fmt.Sprintf("id=%q", *owner.ID))
	mustOK[*s3.PutObjectAclOutput](t)(storage.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: bucket, Key: key, GrantRead: grant}))
	out := mustOK[*s3.GetObjectOutput](t)(other.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key}))
	out.Body.Close()
	_, err = other.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: bucket, Key: key})
	wantAPI(t, err, "AccessDenied", "")

	acl := mustOK[*s3.GetObjectAclOutput](t)(storage.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: bucket, Key: key}))
	if len(acl.Grants) != 1 || aws.ToString(acl.Grants[0].Grantee.ID) != *owner.ID || acl.Grants[0].Grantee.Type != s3types.TypeCanonicalUser {
		t.Fatalf("grants = %+v", acl.Grants)
	}
	mustOK[*s3.PutObjectAclOutput](t)(storage.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: bucket, Key: key,
		AccessControlPolicy: &s3types.AccessControlPolicy{Owner: acl.Owner, Grants: []s3types.Grant{
			{Grantee: &s3types.Grantee{Type: s3types.TypeCanonicalUser, ID: owner.ID}, Permission: s3types.PermissionReadAcp},
		}},
	}))
	mustOK[*s3.GetObjectAclOutput](t)(other.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: bucket, Key: key}))
	_, err = other.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
	wantAPI(t, err, "AccessDenied", "")

	enforced := aws.String("acl-disabled")
	mustOK[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: enforced}))
	_, err = storage.PutObject(ctx, &s3.PutObjectInput{Bucket: enforced, Key: key, GrantRead: grant, Body: strings.NewReader("data")})
	wantAPI(t, err, "AccessControlListNotSupported", "The bucket does not allow ACLs")
	mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: enforced, Key: key, ACL: s3types.ObjectCannedACLBucketOwnerFullControl}))
	_, err = storage.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: enforced, Key: key, ACL: s3types.ObjectCannedACLPrivate})
	wantAPI(t, err, "AccessControlListNotSupported", "")
}

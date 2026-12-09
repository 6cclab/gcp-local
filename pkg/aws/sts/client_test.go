package sts_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssts "github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

func start(t *testing.T) (*awstest.Stack, *awssts.Client) {
	t.Helper()
	st := awstest.New(t)
	now := func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	svc := sts.New(st.Creds, nil, now)
	st.Edge.Handle("sts", svc.Handler())
	st.Edge.UnsignedActions("sts", sts.UnsignedActions...)
	return st, awssts.NewFromConfig(st.Config())
}

func TestGetCallerIdentityDefaultAccount(t *testing.T) {
	_, client := start(t)
	out, err := client.GetCallerIdentity(context.Background(), &awssts.GetCallerIdentityInput{})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.Account) != "000000000000" || aws.ToString(out.Arn) != "arn:aws:iam::000000000000:root" {
		t.Errorf("identity = %s %s", aws.ToString(out.Account), aws.ToString(out.Arn))
	}
}

func TestAssumeRoleCredentialsActAsTheRole(t *testing.T) {
	st, client := start(t)
	ctx := context.Background()
	out, err := client.AssumeRole(ctx, &awssts.AssumeRoleInput{
		RoleArn:         aws.String("arn:aws:iam::123456789012:role/deploy/app"),
		RoleSessionName: aws.String("ci"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := out.Credentials
	if !strings.HasPrefix(aws.ToString(c.AccessKeyId), "ASIA") || aws.ToString(c.SessionToken) == "" {
		t.Errorf("credentials = %+v", c)
	}
	if want := time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC); !c.Expiration.Equal(want) {
		t.Errorf("expiration = %v, want %v (an hour on the service clock)", c.Expiration, want)
	}
	if got := aws.ToString(out.AssumedRoleUser.Arn); got != "arn:aws:sts::123456789012:assumed-role/app/ci" {
		t.Errorf("assumed role arn = %s", got)
	}

	as := awssts.NewFromConfig(st.ConfigAs(*c.AccessKeyId, *c.SecretAccessKey, *c.SessionToken))
	id, err := as.GetCallerIdentity(ctx, &awssts.GetCallerIdentityInput{})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(id.Account) != "123456789012" || aws.ToString(id.Arn) != aws.ToString(out.AssumedRoleUser.Arn) {
		t.Errorf("identity with session credentials = %s %s", aws.ToString(id.Account), aws.ToString(id.Arn))
	}
	if !strings.HasSuffix(aws.ToString(id.UserId), ":ci") {
		t.Errorf("user id = %s, want ROLEID:ci", aws.ToString(id.UserId))
	}
}

func TestAssumeRoleWithWebIdentityIsUnsigned(t *testing.T) {
	_, client := start(t)
	out, err := client.AssumeRoleWithWebIdentity(context.Background(), &awssts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String("arn:aws:iam::000000000000:role/gha"),
		RoleSessionName:  aws.String("run-1"),
		WebIdentityToken: aws.String("any.jwt.token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.AssumedRoleUser.Arn) != "arn:aws:sts::000000000000:assumed-role/gha/run-1" {
		t.Errorf("arn = %s", aws.ToString(out.AssumedRoleUser.Arn))
	}
}

func TestAssumeRoleRejectsBadInput(t *testing.T) {
	_, client := start(t)
	_, err := client.AssumeRole(context.Background(), &awssts.AssumeRoleInput{
		RoleArn: aws.String("not-an-arn"), RoleSessionName: aws.String("s1"),
	})
	var ae smithy.APIError
	if !errors.As(err, &ae) || ae.ErrorCode() != "ValidationError" {
		t.Fatalf("err = %v, want ValidationError", err)
	}
}

func TestParseRoleArn(t *testing.T) {
	cases := []struct {
		arn, account, name string
		ok                 bool
	}{
		{"arn:aws:iam::123456789012:role/app", "123456789012", "app", true},
		{"arn:aws:iam::123456789012:role/a/b/app", "123456789012", "app", true},
		{"arn:aws:iam::123456789012:user/app", "", "", false},
		{"arn:aws:iam::12345:role/app", "", "", false},
		{"arn:aws:iam::123456789012:role/", "", "", false},
	}
	for _, c := range cases {
		account, name, ok := sts.ParseRoleArn(c.arn)
		if account != c.account || name != c.name || ok != c.ok {
			t.Errorf("ParseRoleArn(%q) = %q %q %v", c.arn, account, name, ok)
		}
	}
}

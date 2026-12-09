package rds_test

import (
	"database/sql"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/rds/auth"
	iamsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	sdk "github.com/aws/aws-sdk-go-v2/service/rds"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

// With IAM enforcement on, a database token only gets a connection when the
// principal that signed it is allowed rds-db:connect on the dbuser ARN, which
// names the instance's DbiResourceId and the database user.
func TestDockerPostgresIAMNeedsRDSDBConnect(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run tests that need Docker")
	}
	clock := awstest.NewClock()
	clock.Advance(time.Since(clock.Now()))
	cfg := &awslocal.Config{StateDir: t.TempDir(), DefaultRegion: awslocal.DefaultRegion, IAMEnforcement: "enforce", VerifySignatures: true}
	st, err := stack.Open(cfg, stack.Options{Runtime: &containers.Docker{}, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	edge := &awstest.Stack{URL: server.URL, Edge: st.Edge, Creds: st.Creds, StateDir: cfg.StateDir}
	ctx := t.Context()

	root := edge.Config()
	admin := iamsdk.NewFromConfig(root)
	if _, err := admin.CreateUser(ctx, &iamsdk.CreateUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	key, err := admin.CreateAccessKey(ctx, &iamsdk.CreateAccessKeyInput{UserName: aws.String("alice")})
	if err != nil {
		t.Fatal(err)
	}
	alice := credentials.NewStaticCredentialsProvider(aws.ToString(key.AccessKey.AccessKeyId), aws.ToString(key.AccessKey.SecretAccessKey), "")

	api := sdk.NewFromConfig(root)
	input := createInput("connect-instance")
	input.EnableIAMDatabaseAuthentication = aws.Bool(true)
	out, err := api.CreateDBInstance(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := out.DBInstance.Endpoint
	addr := net.JoinHostPort(aws.ToString(endpoint.Address), strconv.Itoa(int(aws.ToInt32(endpoint.Port))))
	described, err := api.DescribeDBInstances(ctx, &sdk.DescribeDBInstancesInput{DBInstanceIdentifier: input.DBInstanceIdentifier})
	if err != nil {
		t.Fatal(err)
	}
	resourceID := aws.ToString(described.DBInstances[0].DbiResourceId)
	owner, err := dbserver.DialPostgres(ctx, addr, aws.ToString(input.MasterUsername), aws.ToString(input.MasterUserPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	for _, name := range []string{"reader", "writer"} {
		if _, err := owner.ExecContext(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN; GRANT rds_iam TO %s", name, name)); err != nil {
			t.Fatal(err)
		}
	}

	connect := func(user string) error {
		t.Helper()
		clock.Advance(time.Since(clock.Now()))
		token, err := auth.BuildAuthToken(ctx, addr, awslocal.DefaultRegion, user, alice)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("pgx", fmt.Sprintf("host=localhost port=%d user=%s password=%s dbname=app sslmode=require connect_timeout=5", aws.ToInt32(endpoint.Port), user, dbserver.QuoteConnValue(token)))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var one int
		return db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	}
	if err := connect("reader"); err == nil {
		t.Fatal("alice connected without rds-db:connect")
	}
	allow := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Action":"rds-db:connect","Resource":"arn:aws:rds-db:%s:%s:dbuser:%s/reader"}}`, awslocal.DefaultRegion, awslocal.DefaultAccount, resourceID)
	if _, err := admin.PutUserPolicy(ctx, &iamsdk.PutUserPolicyInput{UserName: aws.String("alice"), PolicyName: aws.String("connect"), PolicyDocument: aws.String(allow)}); err != nil {
		t.Fatal(err)
	}
	if err := connect("reader"); err != nil {
		t.Fatalf("alice with rds-db:connect on reader: %v", err)
	}
	if err := connect("writer"); err == nil {
		t.Fatal("alice connected as writer with a policy for reader")
	}
}

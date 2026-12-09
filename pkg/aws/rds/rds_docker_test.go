package rds_test

import (
	"database/sql"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/rds/auth"
	sdk "github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/rds"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

func TestDockerSnapshotRestore(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run tests that need Docker")
	}
	api, clock, _ := client(t, rds.Options{Runtime: &containers.Docker{}})
	ctx := t.Context()
	group, err := api.CreateDBParameterGroup(ctx, &sdk.CreateDBParameterGroupInput{
		DBParameterGroupName: aws.String("postgres-settings"), DBParameterGroupFamily: aws.String("postgres17"), Description: aws.String("Docker parameters"),
	})
	if err != nil {
		t.Fatal(err)
	}
	input := createInput("source")
	input.DBParameterGroupName = group.DBParameterGroup.DBParameterGroupName
	created, err := api.CreateDBInstance(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	connect := func(instance *types.DBInstance) *sql.DB {
		t.Helper()
		conn, err := sql.Open("pgx", fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=app sslmode=disable",
			aws.ToString(instance.Endpoint.Address), aws.ToInt32(instance.Endpoint.Port), aws.ToString(input.MasterUsername),
			dbserver.QuoteConnValue(aws.ToString(input.MasterUserPassword))))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	source := connect(created.DBInstance)
	if _, err := source.ExecContext(ctx, "CREATE TABLE items (value text); INSERT INTO items VALUES ('persisted')"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Second)
	_, err = api.ModifyDBParameterGroup(ctx, &sdk.ModifyDBParameterGroupInput{
		DBParameterGroupName: input.DBParameterGroupName,
		Parameters:           []types.Parameter{{ParameterName: aws.String("max_connections"), ParameterValue: aws.String("77"), ApplyMethod: types.ApplyMethodPendingReboot}},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkConnections := func(db *sql.DB, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, "SHOW max_connections").Scan(&got); err != nil || got != want {
			t.Fatalf("PostgreSQL max_connections = %d, %v; want %d", got, err, want)
		}
	}
	checkConnections(source, 100)
	rebooted, err := api.RebootDBInstance(ctx, &sdk.RebootDBInstanceInput{DBInstanceIdentifier: input.DBInstanceIdentifier})
	if err != nil {
		t.Fatal(err)
	}
	checkConnections(connect(rebooted.DBInstance), 77)
	clock.Advance(time.Second)
	_, err = api.CreateDBSnapshot(ctx, &sdk.CreateDBSnapshotInput{DBInstanceIdentifier: input.DBInstanceIdentifier, DBSnapshotIdentifier: aws.String("backup")})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := api.RestoreDBInstanceFromDBSnapshot(ctx, &sdk.RestoreDBInstanceFromDBSnapshotInput{DBInstanceIdentifier: aws.String("restored"), DBSnapshotIdentifier: aws.String("backup")})
	if err != nil {
		t.Fatal(err)
	}
	var value string
	if err := connect(restored.DBInstance).QueryRowContext(ctx, "SELECT value FROM items").Scan(&value); err != nil || value != "persisted" {
		t.Fatalf("restored row = %q, %v", value, err)
	}
}

func TestDockerPostgresIAM(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run tests that need Docker")
	}
	issued, err := awslocal.OpenCredentials(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { issued.Close() })
	if err := issued.Put(awslocal.Identity{AccessKey: "ASIADATABASEAUTH0000", Secret: "local-iam-secret", SessionToken: "local-iam-session", Account: awslocal.DefaultAccount, Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	api, clock, _ := client(t, rds.Options{Runtime: &containers.Docker{}, Credentials: issued})
	ctx := t.Context()
	input := createInput("iam-instance")
	input.EnableIAMDatabaseAuthentication = aws.Bool(true)
	out, err := api.CreateDBInstance(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := out.DBInstance.Endpoint
	addr := net.JoinHostPort(aws.ToString(endpoint.Address), strconv.Itoa(int(aws.ToInt32(endpoint.Port))))
	admin, err := dbserver.DialPostgres(ctx, addr, aws.ToString(input.MasterUsername), aws.ToString(input.MasterUserPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, "CREATE ROLE tokenuser LOGIN PASSWORD 'ordinary-password'; GRANT rds_iam TO tokenuser"); err != nil {
		t.Fatal(err)
	}
	token, err := auth.BuildAuthToken(ctx, addr, "us-east-1", "tokenuser", credentials.NewStaticCredentialsProvider("ASIADATABASEAUTH0000", "local-iam-secret", "local-iam-session"))
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Now().Sub(clock.Now()))
	check := func(password string, wantOK bool) {
		t.Helper()
		db, err := sql.Open("pgx", fmt.Sprintf("host=localhost port=%d user=tokenuser password=%s dbname=app sslmode=require connect_timeout=5", aws.ToInt32(endpoint.Port), dbserver.QuoteConnValue(password)))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var one int
		err = db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
		if wantOK && (err != nil || one != 1) || !wantOK && err == nil {
			t.Fatalf("login success wanted %t, SELECT 1 = %d, %v", wantOK, one, err)
		}
	}
	check("ordinary-password", false)
	check(token, true)
	check(token+"x", false)
	clock.Advance(16 * time.Minute)
	check(token, false)
}

func TestDockerMySQLFamilySnapshotRestore(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run tests that need Docker")
	}
	for _, engine := range []string{"mysql", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			api, clock, _ := client(t, rds.Options{Runtime: &containers.Docker{}})
			ctx := t.Context()
			input := createInput("source")
			input.Engine = aws.String(engine)
			if engine == "mysql" {
				input.MasterUsername = aws.String("root")
			}
			created, err := api.CreateDBInstance(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			connect := func(instance *types.DBInstance, password string) *sql.DB {
				t.Helper()
				address := net.JoinHostPort(aws.ToString(instance.Endpoint.Address), strconv.Itoa(int(aws.ToInt32(instance.Endpoint.Port))))
				db, err := dbserver.DialMySQL(ctx, address, aws.ToString(input.MasterUsername), password)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				return db
			}
			source := connect(created.DBInstance, aws.ToString(input.MasterUserPassword))
			for _, stmt := range []string{"CREATE TABLE app.items (value TEXT)", "INSERT INTO app.items VALUES ('persisted')"} {
				if _, err := source.ExecContext(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
			clock.Advance(2 * time.Second)
			_, err = api.ModifyDBInstance(ctx, &sdk.ModifyDBInstanceInput{DBInstanceIdentifier: input.DBInstanceIdentifier, MasterUserPassword: aws.String("changed-password")})
			if err != nil {
				t.Fatal(err)
			}
			connect(created.DBInstance, "changed-password")
			clock.Advance(time.Second)
			_, err = api.CreateDBSnapshot(ctx, &sdk.CreateDBSnapshotInput{DBInstanceIdentifier: input.DBInstanceIdentifier, DBSnapshotIdentifier: aws.String("backup")})
			if err != nil {
				t.Fatal(err)
			}
			restored, err := api.RestoreDBInstanceFromDBSnapshot(ctx, &sdk.RestoreDBInstanceFromDBSnapshotInput{DBInstanceIdentifier: aws.String("restored"), DBSnapshotIdentifier: aws.String("backup")})
			if err != nil {
				t.Fatal(err)
			}
			var value string
			err = connect(restored.DBInstance, "changed-password").QueryRowContext(ctx, "SELECT value FROM app.items").Scan(&value)
			if err != nil || value != "persisted" {
				t.Fatalf("restored row = %q, %v", value, err)
			}
		})
	}
}

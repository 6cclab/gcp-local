package cloudsql

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1beta4"

	"github.com/6cclab/stackyard/pkg/containers"
)

// These tests run real PostgreSQL and MySQL servers in Docker. They pull
// images and take a minute or two, so they run only with
// STACKYARD_DOCKER_TESTS=1.
func dockerTest(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run tests that need Docker")
	}
}

// realEnv is a Service with the real runtime and real connections.
func realEnv(t *testing.T, dir string) (*Service, *sqladmin.Service) {
	t.Helper()
	svc, err := Open(dir, Options{Runtime: &containers.Docker{}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	api, err := sqladmin.NewService(context.Background(), option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close(); svc.Close() })
	return svc, api
}

// doneFn returns a function that waits for an operation to finish, and
// fails the test if it fails.
func doneFn(t *testing.T, api *sqladmin.Service) func(*sqladmin.Operation, error) {
	return func(op *sqladmin.Operation, err error) {
		t.Helper()
		waitDone(t, api, op, err)
	}
}

func waitDone(t *testing.T, api *sqladmin.Service, op *sqladmin.Operation, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Minute); op.Status != "DONE"; time.Sleep(500 * time.Millisecond) { // backstop: an image pull
		if time.Now().After(deadline) {
			t.Fatalf("%s %s never finished", op.OperationType, op.Name)
		}
		if op, err = api.Operations.Get(project, op.Name).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if op.Error != nil {
		var messages []string
		for _, failure := range op.Error.Errors {
			messages = append(messages, failure.Code+": "+failure.Message)
		}
		t.Fatalf("%s failed: %s", op.OperationType, strings.Join(messages, "; "))
	}
}

// viaSocket runs a client in its own container, as Cloud Run runs an app: the
// socket volume mounted at /cloudsql and a user that isn't root. It returns
// what the client printed.
func viaSocket(t *testing.T, svc *Service, image string, command ...string) string {
	t.Helper()
	var out bytes.Buffer
	code, err := (&containers.Docker{}).Run(context.Background(), containers.Container{
		Image: image, Name: "gcp-local-test-sql-socket-" + svc.stateKey, User: "65534:65534", Command: command,
		Mounts: map[string]string{containers.CloudSQLVolume(svc.stateKey): "/cloudsql"},
	}, &out)
	if err != nil || code != 0 {
		t.Fatalf("client through the socket: exit %d, %v\n%s", code, err, out.String())
	}
	return strings.TrimSpace(out.String())
}

func TestDockerPostgres(t *testing.T) {
	dockerTest(t)
	dir := t.TempDir()
	svc, api := realEnv(t, dir)
	done := doneFn(t, api)
	done(api.Instances.Insert(project, &sqladmin.DatabaseInstance{
		Name: "pg", Region: "europe-west1", DatabaseVersion: "POSTGRES_16", RootPassword: "root'pw",
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"},
	}).Do())
	dsn := func(user, password, db string) string {
		inst, err := svc.getInstance(project, "pg", "")
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("host=127.0.0.1 port=%d user=%s password=%s dbname=%s sslmode=disable", inst["gcpLocalPort"], user, quoteConnValue(password), db)
	}

	// The built-in user logs in with the root password.
	root := open(t, "pgx", dsn("postgres", "root'pw", "postgres"))
	var one int
	if err := root.QueryRow("SELECT 1").Scan(&one); err != nil {
		t.Fatalf("log in as postgres: %v", err)
	}

	done(api.Databases.Insert(project, "pg", &sqladmin.Database{Name: "shop"}).Do())
	done(api.Users.Insert(project, "pg", &sqladmin.User{Name: "app", Password: "it's \\ a secret"}).Do())
	users, err := api.Users.List(project, "pg").Do()
	if err != nil || len(users.Items) != 2 {
		t.Fatalf("users: %+v %v", users, err)
	}
	db, err := api.Databases.Get(project, "pg", "shop").Do()
	if err != nil || db.Charset != "UTF8" || !strings.HasSuffix(db.Collation, ".UTF8") {
		t.Errorf("database: %+v %v", db, err)
	}

	app := open(t, "pgx", dsn("app", "it's \\ a secret", "shop"))
	if _, err := app.Exec("CREATE TABLE orders (id int PRIMARY KEY, item text)"); err != nil {
		t.Fatalf("create a table as app: %v", err)
	}
	if _, err := app.Exec("INSERT INTO orders VALUES (1, 'book')"); err != nil {
		t.Fatal(err)
	}
	bad := open(t, "pgx", dsn("app", "wrong", "shop"))
	if err := bad.Ping(); err == nil {
		t.Error("logged in with the wrong password")
	}

	// A new password replaces the old one.
	done(api.Users.Update(project, "pg", &sqladmin.User{Password: "second"}).Name("app").Do())
	if err := open(t, "pgx", dsn("app", "second", "shop")).Ping(); err != nil {
		t.Errorf("log in with the new password: %v", err)
	}
	if err := open(t, "pgx", dsn("app", "it's \\ a secret", "shop")).Ping(); err == nil {
		t.Error("logged in with the old password")
	}

	// The data survives gcp-local restarting.
	svc.Close()
	svc, api = realEnv(t, dir)
	done = doneFn(t, api)
	if _, err := api.Databases.List(project, "pg").Do(); err != nil {
		t.Fatal(err)
	}
	var item string
	if err := open(t, "pgx", dsn("app", "second", "shop")).QueryRow("SELECT item FROM orders WHERE id = 1").Scan(&item); err != nil || item != "book" {
		t.Errorf("row after restart: %q %v", item, err)
	}

	// A Cloud Run container reaches the server through its socket, the
	// server having replaced the one its stopped container left.
	if got := viaSocket(t, svc, "postgres:16", "env", "PGPASSWORD=second", "psql", "host=/cloudsql/my-project:europe-west1:pg user=app dbname=shop", "-tAc", "SELECT item FROM orders"); got != "book" {
		t.Errorf("row through the socket: %q", got)
	}

	// Dropping the table, so the user can go (as in Cloud SQL, a role that
	// owns objects can't be dropped).
	if _, err := open(t, "pgx", dsn("app", "second", "shop")).Exec("DROP TABLE orders"); err != nil {
		t.Fatal(err)
	}
	done(api.Users.Delete(project, "pg").Name("app").Do())
	done(api.Databases.Delete(project, "pg", "shop").Do())
	done(api.Instances.Delete(project, "pg").Do())
	if _, err := api.Instances.Get(project, "pg").Do(); err == nil {
		t.Error("the instance is still there")
	}
}

func TestDockerMySQL(t *testing.T) {
	dockerTest(t)
	svc, api := realEnv(t, t.TempDir())
	done := doneFn(t, api)
	done(api.Instances.Insert(project, &sqladmin.DatabaseInstance{
		Name: "my", Region: "europe-west1", DatabaseVersion: "MYSQL_8_0", RootPassword: "root'pw",
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"},
	}).Do())
	dsn := func(user, password, db string) string {
		inst, err := svc.getInstance(project, "my", "")
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s:%s@tcp(%s)/%s", user, password, net.JoinHostPort("127.0.0.1", fmt.Sprint(inst["gcpLocalPort"])), db)
	}
	if err := open(t, "mysql", dsn("root", "root'pw", "")).Ping(); err != nil {
		t.Fatalf("log in as root: %v", err)
	}
	done(api.Databases.Insert(project, "my", &sqladmin.Database{Name: "shop"}).Do())
	done(api.Users.Insert(project, "my", &sqladmin.User{Name: "app", Password: "s3cret"}).Do())
	users, err := api.Users.List(project, "my").Do()
	if err != nil || len(users.Items) != 2 || users.Items[0].Name != "app" || users.Items[0].Host != "%" || users.Items[1].Name != "root" {
		t.Fatalf("users: %+v %v", users.Items, err)
	}
	db, err := api.Databases.Get(project, "my", "shop").Do()
	if err != nil || db.Charset != "utf8" || db.Collation != "utf8_general_ci" {
		t.Errorf("database: %+v %v", db, err)
	}
	app := open(t, "mysql", dsn("app", "s3cret", "shop"))
	if _, err := app.Exec("CREATE TABLE orders (id int PRIMARY KEY, item varchar(20))"); err != nil {
		t.Fatalf("create a table as app: %v", err)
	}
	if _, err := app.Exec("INSERT INTO orders VALUES (1, 'book')"); err != nil {
		t.Fatal(err)
	}
	var item string
	if err := app.QueryRow("SELECT item FROM orders WHERE id = 1").Scan(&item); err != nil || item != "book" {
		t.Errorf("row: %q %v", item, err)
	}
	if got := viaSocket(t, svc, "mysql:8.0", "mysql", "--socket=/cloudsql/my-project:europe-west1:my", "-uapp", "-ps3cret", "shop", "-NBe", "SELECT item FROM orders"); !strings.HasSuffix(got, "book") {
		t.Errorf("row through the socket: %q", got)
	}
	// Terraform deletes root@%, as it does on Cloud SQL: the server stays
	// manageable.
	done(api.Users.Delete(project, "my").Host("%").Name("root").Do())
	done(api.Users.Delete(project, "my").Host("%").Name("app").Do())
	if users, _ = api.Users.List(project, "my").Do(); len(users.Items) != 0 {
		t.Errorf("users left: %+v", users.Items)
	}
	done(api.Instances.Delete(project, "my").Do())
}

// open connects to a database, closing the connection with the test.
func open(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

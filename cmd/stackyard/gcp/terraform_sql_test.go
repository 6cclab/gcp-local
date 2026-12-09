package gcp

// The Cloud SQL example's checks: the servers Terraform made are real, and
// the users it made can log in and use their databases.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func init() {
	examples = append(examples, example{
		dir: "sql", files: []string{"main.tf"}, resources: 10, docker: true,
		imports: []importCheck{
			{"google_sql_database_instance.orders", "my-project/orders-db", []string{`"POSTGRES_16"`, `"db-f1-micro"`}},
			{"google_sql_database.orders", "my-project/orders-db/orders", []string{`"orders"`}},
			{"google_sql_user.orders_app", "my-project/orders-db/orders-app", []string{`"orders-app"`}},
			{"google_sql_user.orders_iam", "my-project/orders-db/orders-dev@example.com", []string{`"CLOUD_IAM_USER"`}},
		},
		applyAfterImport: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/sql/v1beta4/projects/my-project/instances", sqlBase(base))
		},
		listKey:    "items",
		afterApply: checkSQL,
	})
}

// sqlBase is the port of the Cloud SQL service. Tests don't hard-code it: it
// depends on which services this build has.
func sqlBase(base int) int { return base + slices.Index(gcplocal.ServiceNames, "sql") }

// sqlAddress asks the Admin API where an instance's server listens.
func sqlAddress(t *testing.T, base int, instance string) string {
	t.Helper()
	res, err := http.Get(fmt.Sprintf("http://localhost:%d/sql/v1beta4/projects/my-project/instances/%s", sqlBase(base), instance))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var inst struct {
		State        string
		IPAddresses  []struct{ IPAddress string }
		GCPLocalPort int
	}
	if err := json.NewDecoder(res.Body).Decode(&inst); err != nil || res.StatusCode != 200 {
		t.Fatalf("get instance %s: %d %v", instance, res.StatusCode, err)
	}
	if inst.State != "RUNNABLE" || len(inst.IPAddresses) == 0 || inst.GCPLocalPort == 0 {
		t.Fatalf("instance %s: %+v", instance, inst)
	}
	return fmt.Sprintf("%s:%d", inst.IPAddresses[0].IPAddress, inst.GCPLocalPort)
}

func sqlQuery(t *testing.T, driver, dsn string, stmts ...string) {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %q: %v", dsn, s, err)
		}
	}
}

func sqlScan(t *testing.T, driver, dsn, query string) string {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var got string
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("%s: %q: %v", dsn, query, err)
	}
	return got
}

// checkSQL logs in to both servers as the users Terraform made, and creates
// and reads a table in each database. The PostgreSQL table is dropped again:
// as in Cloud SQL, a user that owns objects can't be deleted.
func checkSQL(t *testing.T, base int, output func(string) string) {
	if got := output("orders_connection_name"); got != "my-project:europe-west1:orders-db" {
		t.Errorf("connection name: %s", got)
	}
	if got := output("orders_address"); got != "127.0.0.1" {
		t.Errorf("address: %s", got)
	}

	pg := sqlAddress(t, base, "orders-db")
	pgDSN := func(user, password, db string) string {
		host, port, _ := net.SplitHostPort(pg)
		return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable", host, port, user, password, db)
	}
	if got := sqlScan(t, "pgx", pgDSN("postgres", "postgres-password-1", "postgres"), "SELECT current_user"); got != "postgres" {
		t.Errorf("logged in as %q", got)
	}
	app := pgDSN("orders-app", "orders-app-password-1", "orders")
	sqlQuery(t, "pgx", app, "CREATE TABLE orders (id int PRIMARY KEY, item text)", "INSERT INTO orders VALUES (1, 'book')")
	if got := sqlScan(t, "pgx", app, "SELECT item FROM orders WHERE id = 1"); got != "book" {
		t.Errorf("PostgreSQL row: %q", got)
	}
	sqlQuery(t, "pgx", app, "DROP TABLE orders")

	// A Cloud Run job connects through the instance's socket.
	if succeeded := runJob(t, base, "orders-check"); succeeded != 1 {
		t.Errorf("orders-check: %d of 1 tasks succeeded", succeeded)
	}

	my := sqlAddress(t, base, "reports-db")
	reports := fmt.Sprintf("reports-app:reports-app-password-1@tcp(%s)/reports", my)
	sqlQuery(t, "mysql", reports, "CREATE TABLE sales (id int PRIMARY KEY, item varchar(20))", "INSERT INTO sales VALUES (1, 'book')")
	if got := sqlScan(t, "mysql", reports, "SELECT item FROM sales WHERE id = 1"); got != "book" {
		t.Errorf("MySQL row: %q", got)
	}
}

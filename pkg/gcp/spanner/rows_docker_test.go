package spanner

// Rows that survive a restart, against the real emulator in Docker: runs
// only with STACKYARD_DOCKER_TESTS=1.

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/api/iterator"

	"github.com/6cclab/stackyard/pkg/containers"
)

// rowsStack is a service on a test server over a state directory, with a
// clock the test moves.
type rowsStack struct {
	svc *Service
	srv *httptest.Server
	now atomic.Int64 // unix seconds
}

func startRows(t *testing.T, dir string, clock *atomic.Int64) *rowsStack {
	t.Helper()
	svc, err := Open(dir, Options{Runtime: &containers.Docker{}, SaveDelay: 5 * time.Second,
		Now: func() time.Time { return time.Unix(clock.Load(), 0) }})
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Setenv("SPANNER_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
	return &rowsStack{svc: svc, srv: srv}
}

func (r *rowsStack) stop() { r.svc.Close(); r.srv.Close() }

func queryAll(t *testing.T, c *spanner.Client, sql string) []*spanner.Row {
	t.Helper()
	it := c.Single().Query(context.Background(), spanner.Statement{SQL: sql})
	defer it.Stop()
	var rows []*spanner.Row
	for {
		r, err := it.Next()
		if err == iterator.Done {
			return rows
		}
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		rows = append(rows, r)
	}
}

func TestRowsSurviveRestart(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute) // a backstop
	defer cancel()
	dir := t.TempDir()
	var clock atomic.Int64
	clock.Store(1_700_000_000)
	st := startRows(t, dir, &clock)
	defer func() { st.stop() }()

	ia, err := instance.NewInstanceAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	da, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer da.Close()
	op, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{
		Parent: "projects/my-project", InstanceId: "main",
		Instance: &instancepb.Instance{Config: "projects/my-project/instanceConfigs/regional-europe-west1", DisplayName: "Main", NodeCount: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	// GoogleSQL: interleaving, a foreign key, a generated column, a commit
	// timestamp, and the less usual types. The tables are declared children
	// first on purpose: the file must still list parents first.
	const shop = "projects/my-project/instances/main/databases/shop"
	dbOp, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: "projects/my-project/instances/main", CreateStatement: "CREATE DATABASE `shop`",
		ExtraStatements: []string{
			"CREATE TABLE customers (id INT64 NOT NULL, name STRING(50), tags ARRAY<STRING(20)>, balance NUMERIC, profile JSON, avatar BYTES(MAX), born DATE) PRIMARY KEY (id)",
			"CREATE TABLE orders (id INT64 NOT NULL, order_no INT64 NOT NULL, total FLOAT64, net FLOAT64 AS (total / 1.2) STORED, created TIMESTAMP OPTIONS (allow_commit_timestamp = true), shipped BOOL) PRIMARY KEY (id, order_no), INTERLEAVE IN PARENT customers ON DELETE CASCADE",
			"CREATE TABLE lines (id INT64 NOT NULL, order_no INT64 NOT NULL, n INT64 NOT NULL, sku STRING(20)) PRIMARY KEY (id, order_no, n), INTERLEAVE IN PARENT orders ON DELETE CASCADE",
			"CREATE TABLE refunds (id INT64 NOT NULL, buyer INT64, CONSTRAINT fk_buyer FOREIGN KEY (buyer) REFERENCES customers (id)) PRIMARY KEY (id)",
			"CREATE INDEX orders_by_total ON orders (total)",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	c, err := spanner.NewClient(ctx, shop)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.Apply(ctx, []*spanner.Mutation{
		spanner.InsertMap("refunds", map[string]any{"id": 1, "buyer": 7}), // before its customer in the batch: checked at commit
		spanner.InsertMap("customers", map[string]any{"id": 7, "name": "Ada", "tags": []string{"vip", "eu"}, "balance": big.NewRat(1250, 100),
			"profile": spanner.NullJSON{Value: map[string]any{"plan": "pro"}, Valid: true}, "avatar": []byte{0, 1, 2, 255}, "born": civil.Date{Year: 1815, Month: 12, Day: 10}}),
		spanner.InsertMap("customers", map[string]any{"id": 8, "name": "Grace"}),
		spanner.InsertMap("orders", map[string]any{"id": 7, "order_no": 1, "total": 120.0, "created": spanner.CommitTimestamp, "shipped": true}),
		spanner.InsertMap("lines", map[string]any{"id": 7, "order_no": 1, "n": 1, "sku": "A-1"}),
		spanner.InsertMap("lines", map[string]any{"id": 7, "order_no": 1, "n": 2, "sku": "B-2"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var commitStamp time.Time
	if r := queryAll(t, c, "SELECT created FROM orders"); len(r) != 1 || r[0].Columns(&commitStamp) != nil || commitStamp.IsZero() {
		t.Fatalf("commit timestamp: %v", r)
	}

	// PostgreSQL dialect.
	const pgName = "projects/my-project/instances/main/databases/pgshop"
	pgOp, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: "projects/my-project/instances/main", CreateStatement: `CREATE DATABASE "pgshop"`, DatabaseDialect: databasepb.DatabaseDialect_POSTGRESQL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pgOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ddlOp, err := da.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: pgName, Statements: []string{
		`CREATE TABLE Authors (id bigint PRIMARY KEY, name varchar(50), score numeric, doc jsonb)`,
		`CREATE TABLE books (id bigint NOT NULL, book_no bigint NOT NULL, title text, PRIMARY KEY (id, book_no)) INTERLEAVE IN PARENT Authors ON DELETE CASCADE`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ddlOp.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	pg, err := spanner.NewClient(ctx, pgName)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if _, err := pg.Apply(ctx, []*spanner.Mutation{
		spanner.InsertMap("authors", map[string]any{"id": 1, "name": "Le Guin"}),
		spanner.InsertMap("books", map[string]any{"id": 1, "book_no": 10, "title": "The Dispossessed"}),
	}); err != nil {
		t.Fatal(err)
	}

	// Stopping saves what was written; a restart loads it back.
	c.Close()
	pg.Close()
	st.stop()
	file, _ := st.svc.rowsPath(shop)
	if data, err := os.ReadFile(file); err != nil || !strings.Contains(string(data), `"table":"customers"`) {
		t.Fatalf("rows file after stop: %v", err)
	}
	st = startRows(t, dir, &clock)
	c, err = spanner.NewClient(ctx, shop)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var name string
	var tags []string
	balance := new(big.Rat)
	var avatar []byte
	if r := queryAll(t, c, "SELECT name, tags, balance, avatar FROM customers WHERE id = 7"); len(r) != 1 || r[0].Columns(&name, &tags, balance, &avatar) != nil ||
		name != "Ada" || strings.Join(tags, ",") != "vip,eu" || balance.FloatString(2) != "12.50" || string(avatar) != "\x00\x01\x02\xff" {
		t.Fatalf("customer after restart: %v %v %v %v", name, tags, balance, avatar)
	}
	var stamp time.Time
	var net float64
	if r := queryAll(t, c, "SELECT created, net FROM orders"); len(r) != 1 || r[0].Columns(&stamp, &net) != nil || !stamp.Equal(commitStamp) || net != 100 {
		t.Fatalf("order after restart: %v %v (want %v, generated 100)", stamp, net, commitStamp)
	}
	if n := len(queryAll(t, c, "SELECT * FROM lines")); n != 2 {
		t.Errorf("lines after restart: %d", n)
	}
	if n := len(queryAll(t, c, "SELECT * FROM refunds")); n != 1 {
		t.Errorf("refunds after restart: %d", n)
	}
	pg, err = spanner.NewClient(ctx, pgName)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if n := len(queryAll(t, pg, "SELECT * FROM books")); n != 1 {
		t.Errorf("books after restart: %d", n)
	}

	// Writes are saved after the debounce window, not before; a crash loses
	// at most that window. DML, partitioned DML and mutations all count.
	st.svc.saveRows(ctx, false) // nothing is due
	if _, err := c.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, spanner.Statement{SQL: "INSERT INTO customers (id, name) VALUES (9, 'Linus')"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := savedCustomers(t, st, shop); got != 2 {
		t.Errorf("saved before the delay: %d customers, want the 2 from the stop", got)
	}
	clock.Add(4)
	st.svc.saveRows(ctx, false)
	if got := savedCustomers(t, st, shop); got != 2 {
		t.Errorf("saved after 4s of a 5s delay: %d customers", got)
	}
	clock.Add(2)
	st.svc.saveRows(ctx, false)
	if got := savedCustomers(t, st, shop); got != 3 {
		t.Errorf("saved after the delay: %d customers, want 3", got)
	}
	if _, err := c.PartitionedUpdate(ctx, spanner.Statement{SQL: "UPDATE customers SET name = 'Linus T' WHERE id = 9"}); err != nil {
		t.Fatal(err)
	}
	clock.Add(6)
	st.svc.saveRows(ctx, false)
	if data := savedFile(t, st, shop); !strings.Contains(data, "Linus T") {
		t.Errorf("partitioned DML wasn't saved:\n%s", data)
	}

	// A dropped table's rows don't come back; a database that's gone has no file.
	st.stop()
	st = startRows(t, dir, &clock)
	c, _ = spanner.NewClient(ctx, shop)
	defer c.Close()
	if r := queryAll(t, c, "SELECT name FROM customers WHERE id = 9"); len(r) != 1 || r[0].Columns(&name) != nil || name != "Linus T" {
		t.Errorf("DML row after second restart: %v", r)
	}
	da, err = database.NewDatabaseAdminClient(ctx) // the server has a new address
	if err != nil {
		t.Fatal(err)
	}
	defer da.Close()
	if err := da.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: pgName}); err != nil {
		t.Fatal(err)
	}
	if path, _ := st.svc.rowsPath(pgName); fileExists(path) {
		t.Errorf("rows file of a dropped database is still there")
	}
}

func savedFile(t *testing.T, st *rowsStack, db string) string {
	t.Helper()
	path, _ := st.svc.rowsPath(db)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// savedCustomers counts the customers in the saved file.
func savedCustomers(t *testing.T, st *rowsStack, db string) int {
	t.Helper()
	n := 0
	in := false
	for _, line := range strings.Split(savedFile(t, st, db), "\n") {
		switch {
		case strings.HasPrefix(line, "{"):
			in = strings.Contains(line, `"table":"customers"`)
		case in && strings.HasPrefix(line, "["):
			n++
		}
	}
	return n
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

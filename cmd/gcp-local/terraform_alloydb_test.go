package main

// The AlloyDB example's checks: the server Terraform made is a real
// PostgreSQL, the users it made can log in, and Google's client sees the same
// instance, users and backup.

import (
	"context"
	"fmt"
	"net"
	"testing"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

func checkAlloyDB(t *testing.T, base int, output func(string) string) {
	ctx := context.Background()
	address := output("primary_address")
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("primary_address %q: %v", address, err)
	}
	dsn := func(user, password string) string {
		return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=postgres sslmode=disable", host, port, user, password)
	}

	// The initial user and the user Terraform made log in, on PostgreSQL 15.
	if got := sqlScan(t, "pgx", dsn("orders-admin", "orders-admin-password-1"), "SELECT current_user"); got != "orders-admin" {
		t.Errorf("logged in as %q", got)
	}
	if got := sqlScan(t, "pgx", dsn("orders-app", "orders-app-password-1"), "SHOW server_version"); len(got) < 3 || got[:3] != "15." {
		t.Errorf("server version %q", got)
	}
	if got := sqlScan(t, "pgx", dsn("orders-iam@example.com", "gcp-local:user:orders-iam@example.com"), "SELECT current_user"); got != "orders-iam@example.com" {
		t.Errorf("IAM database login: %q", got)
	}
	if got := sqlScan(t, "pgx", dsn("orders-app", "orders-app-password-1"), "SHOW work_mem"); got != "8MB" {
		t.Errorf("work_mem = %q, want 8MB", got)
	}
	app := dsn("orders-app", "orders-app-password-1")
	sqlQuery(t, "pgx", app, "CREATE TABLE orders (id int PRIMARY KEY, item text)", "INSERT INTO orders VALUES (1, 'book')")
	if got := sqlScan(t, "pgx", app, "SELECT item FROM orders WHERE id = 1"); got != "book" {
		t.Errorf("row: %q", got)
	}
	sqlQuery(t, "pgx", app, "DROP TABLE orders") // a user that owns objects can't be deleted

	// Google's client sees what Terraform made.
	client, err := alloydb.NewAlloyDBAdminRESTClient(ctx, option.WithEndpoint(fmt.Sprintf("http://localhost:%d", base+portIndex("alloydb"))), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const cluster = "projects/my-project/locations/europe-west1/clusters/orders"
	info, err := client.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: cluster + "/instances/orders-primary"})
	if err != nil || info.IpAddress != address || info.PublicIpAddress != address {
		t.Errorf("connection info: %v %v, want %s", info, err, address)
	}
	var users []string
	for it := client.ListUsers(ctx, &alloydbpb.ListUsersRequest{Parent: cluster}); ; {
		u, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u.Name[len(cluster+"/users/"):])
	}
	if fmt.Sprint(users) != "[orders-admin orders-app orders-iam@example.com]" {
		t.Errorf("users: %v", users)
	}
	backup, err := client.GetBackup(ctx, &alloydbpb.GetBackupRequest{Name: "projects/my-project/locations/europe-west1/backups/before-release"})
	if err != nil || backup.State != alloydbpb.Backup_READY || backup.ClusterName != cluster {
		t.Errorf("backup: %v %v", backup, err)
	}
}

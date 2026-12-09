package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// spannerPort is the Spanner service's port in a stack that starts at base.
func spannerPort(base int) int { return base + slices.Index(gcplocal.ServiceNames, "spanner") }

// checkSpannerRows reads the rows checkSpanner wrote, after the stack
// stopped and started again: Spanner's rows are saved when it stops.
func checkSpannerRows(t *testing.T, base int, output func(string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a backstop
	defer cancel()
	c, err := spanner.NewClient(ctx, output("database"),
		option.WithEndpoint(fmt.Sprintf("localhost:%d", spannerPort(base))), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	it := c.Single().Query(ctx, spanner.Statement{SQL: "SELECT id, status, total FROM orders ORDER BY id"})
	defer it.Stop()
	var got []string
	for {
		row, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var id, total int64
		var status string
		if err := row.Columns(&id, &status, &total); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %d", id, status, total))
	}
	if strings.Join(got, ", ") != "1 new 42, 2 paid 7" {
		t.Errorf("orders after a restart: %v", got)
	}
}

// checkSpanner writes and reads rows through Google's Spanner client library,
// in the database Terraform made, and reads back the IAM policies Terraform
// set on it and on its instance.
func checkSpanner(t *testing.T, base int, output func(string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a backstop: the client retries an unavailable service
	defer cancel()
	addr := fmt.Sprintf("localhost:%d", spannerPort(base))
	c, err := spanner.NewClient(ctx, output("database"),
		option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Apply(ctx, []*spanner.Mutation{
		spanner.InsertMap("orders", map[string]any{"id": 1, "status": "new", "total": 42}),
		spanner.InsertMap("orders", map[string]any{"id": 2, "status": "paid", "total": 7}),
	}); err != nil {
		t.Fatal(err)
	}
	// Reading through the index Terraform's DDL made.
	it := c.Single().Query(ctx, spanner.Statement{
		SQL: "SELECT id, total FROM orders@{FORCE_INDEX=orders_by_status} WHERE status = @status", Params: map[string]any{"status": "paid"}})
	defer it.Stop()
	row, err := it.Next()
	var id, total int64
	if err != nil || row.Columns(&id, &total) != nil || id != 2 || total != 7 {
		t.Fatalf("query by status: %d %d %v", id, total, err)
	}
	if _, err := it.Next(); err != iterator.Done {
		t.Errorf("more than one paid order: %v", err)
	}

	for resource, want := range map[string]string{
		"projects/my-project/instances/main":                "user:analyst@example.com",
		"projects/my-project/instances/main/databases/shop": "serviceAccount:orders@my-project.iam.gserviceaccount.com",
	} {
		res, err := http.Post(fmt.Sprintf("http://%s/v1/%s:getIamPolicy", addr, resource), "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		var policy struct{ Bindings []struct{ Members []string } }
		json.NewDecoder(res.Body).Decode(&policy)
		res.Body.Close()
		if len(policy.Bindings) != 1 || len(policy.Bindings[0].Members) != 1 || policy.Bindings[0].Members[0] != want {
			t.Errorf("policy of %s: %+v", resource, policy)
		}
	}
}

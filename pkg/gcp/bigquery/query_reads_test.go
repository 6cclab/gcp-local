package bigquery

import (
	"errors"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
	bq "google.golang.org/api/bigquery/v2"
)

func TestRewritePolicyReads(t *testing.T) {
	tables := map[bqsql.Table]string{
		{Project: "shop-test", Dataset: "sales", Name: "orders"}: "(region = 'US') OR (region = 'CA')",
		{Project: "other-test", Dataset: "ext", Name: "users"}:   "active",
	}
	filter := func(t bqsql.Table) (string, error) { return tables[t], nil }
	for _, tc := range []struct{ name, input, want string }{
		{"aliases and comments", "SELECT orders.id, u.name, 'FROM sales.orders' FROM sales.orders /* JOIN ext.users */ JOIN `other-test.ext.users` u ON u.id=orders.id",
			"SELECT orders.id, u.name, 'FROM sales.orders' FROM (SELECT * FROM `shop-test.sales.orders` WHERE (region = 'US') OR (region = 'CA')) AS `orders` /* JOIN ext.users */ JOIN (SELECT * FROM `other-test.ext.users` WHERE active) u ON u.id=orders.id"},
		{"nested and CTE", "WITH orders AS (SELECT * FROM sales.orders) SELECT * FROM orders",
			"WITH orders AS (SELECT * FROM (SELECT * FROM `shop-test.sales.orders` WHERE (region = 'US') OR (region = 'CA')) AS `orders`) SELECT * FROM orders"},
		{"comma and mixed quotes", "SELECT * FROM orders o, `other-test`.ext.`users`",
			"SELECT * FROM (SELECT * FROM `shop-test.sales.orders` WHERE (region = 'US') OR (region = 'CA')) o, (SELECT * FROM `other-test.ext.users` WHERE active) AS `users`"},
		{"projection except", "SELECT * EXCEPT(region) FROM sales.orders",
			"SELECT * EXCEPT(region) FROM (SELECT * FROM `shop-test.sales.orders` WHERE (region = 'US') OR (region = 'CA')) AS `orders`"},

		{"unaffected", "SELECT 'FROM orders' FROM sales.public", "SELECT 'FROM orders' FROM sales.public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewritePolicyReads(tc.input, "shop-test", "", "sales", filter)
			if err != nil || got != tc.want {
				t.Fatalf("got %q (%v)\nwant %q", got, err, tc.want)
			}
		})
	}
	want := errors.New("no matching grantee")
	_, err := rewritePolicyReads("SELECT * FROM sales.orders", "shop-test", "", "", func(bqsql.Table) (string, error) { return "", want })
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestPolicyPredicate(t *testing.T) {
	policies := []bq.RowAccessPolicy{
		{FilterPredicate: "x = 1", Grantees: []string{"user:a", "user:c"}},
		{FilterPredicate: "x = 2", Grantees: []string{"user:b"}},
		{FilterPredicate: "x = 3", Grantees: []string{"user:a"}},
	}
	for _, tc := range []struct {
		member, filter string
		denied         bool
	}{
		{"user:a", "(x = 1) OR (x = 3)", false}, {"user:b", "(x = 2)", false}, {"user:d", "", true},
	} {
		got, denied := policyPredicate(policies, func(member string) bool { return member == tc.member })
		if got != tc.filter || denied != tc.denied {
			t.Errorf("%s: got %q/%t", tc.member, got, denied)
		}
	}
}

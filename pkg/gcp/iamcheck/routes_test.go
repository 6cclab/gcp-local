package iamcheck

import (
	"net/http/httptest"
	"slices"
	"testing"
)

func perms(checks []routeCheck) []string {
	var out []string
	for _, c := range checks {
		out = append(out, c.perm+" on "+c.resource)
	}
	return out
}

func TestDNSRoutes(t *testing.T) {
	const p = " on projects/shop"
	for _, tc := range []struct {
		method, path string
		want         []string
	}{
		{"GET", "/dns/v1/projects/shop", []string{"dns.projects.get" + p}},
		{"POST", "/dns/v1/projects/shop/managedZones", []string{"dns.managedZones.create" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones", []string{"dns.managedZones.list" + p}},
		{"GET", "/dns/v1beta2/projects/shop/managedZones/z", []string{"dns.managedZones.get" + p}},
		{"PATCH", "/dns/v1/projects/shop/managedZones/z", []string{"dns.managedZones.update" + p}},
		{"DELETE", "/dns/v1/projects/shop/managedZones/z", []string{"dns.managedZones.delete" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones/z/rrsets", []string{"dns.resourceRecordSets.list" + p}},
		{"POST", "/dns/v1/projects/shop/managedZones/z/rrsets", []string{"dns.resourceRecordSets.create" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones/z/rrsets/www.example.com./A", []string{"dns.resourceRecordSets.get" + p}},
		{"PATCH", "/dns/v1/projects/shop/managedZones/z/rrsets/www.example.com./A", []string{"dns.resourceRecordSets.update" + p}},
		{"POST", "/dns/v1/projects/shop/managedZones/z/changes", []string{"dns.changes.create" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones/z/changes/7", []string{"dns.changes.get" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones/z/operations", []string{"dns.managedZoneOperations.list" + p}},
		{"GET", "/dns/v1/projects/shop/policies", []string{"dns.policies.list" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones/public/dnsKeys", []string{"dns.dnsKeys.list" + p}},
		{"GET", "/dns/v1/projects/shop/managedZones/public/dnsKeys/1", []string{"dns.dnsKeys.get" + p}},
		{"POST", "/dns/v1/projects/shop/responsePolicies/r/rules", []string{"dns.responsePolicyRules.create" + p}},
		{"PUT", "/dns/v1/projects/shop/responsePolicies/r", []string{"dns.responsePolicies.update" + p}},
		{"POST", "/dns/v1/projects/shop/managedZones/z:setIamPolicy", []string{"dns.managedZones.setIamPolicy" + p}},
		{"GET", "/v1/dns/projects/shop/managedZones", []string{"dns.managedZones.list" + p}},
		{"POST", "/dns/v1/projects/shop/locations/global/managedZones", []string{"dns.managedZones.create" + p}},
	} {
		got, covered := dnsRoute(httptest.NewRequest(tc.method, tc.path, nil))
		if !covered || !slices.Equal(perms(got), tc.want) {
			t.Errorf("%s %s: %v (covered %v), want %v", tc.method, tc.path, perms(got), covered, tc.want)
		}
		for _, c := range got {
			if !InCatalog(c.perm) {
				t.Errorf("%s %s: %s isn't in the catalog", tc.method, tc.path, c.perm)
			}
		}
	}
	if got, covered := dnsRoute(httptest.NewRequest("POST", "/dns/v1/projects/shop/managedZones/z:testIamPermissions", nil)); !covered || len(got) != 0 {
		t.Errorf("testIamPermissions: %v %v", got, covered)
	}
	if _, covered := dnsRoute(httptest.NewRequest("GET", "/healthz", nil)); covered {
		t.Error("unrelated path is covered")
	}
}

func TestBigQueryRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, path, body string
		want               []string
	}{
		{"POST", "/bigquery/v2/projects/shop/datasets", "", []string{"bigquery.datasets.create on projects/shop"}},
		{"GET", "/bigquery/v2/projects/shop/datasets", "", []string{"bigquery.datasets.get on projects/shop"}},
		{"DELETE", "/bigquery/v2/projects/shop/datasets/d", "", []string{"bigquery.datasets.delete on projects/shop/datasets/d"}},
		{"POST", "/bigquery/v2/projects/shop/datasets/d/tables", "", []string{"bigquery.tables.create on projects/shop/datasets/d"}},
		{"GET", "/bigquery/v2/projects/shop/datasets/d/tables/t", "", []string{"bigquery.tables.get on projects/shop/datasets/d/tables/t"}},
		{"GET", "/bigquery/v2/projects/shop/datasets/d/tables/t/data", "", []string{"bigquery.tables.getData on projects/shop/datasets/d/tables/t"}},
		{"POST", "/bigquery/v2/projects/shop/datasets/d/tables/t/insertAll", "", []string{"bigquery.tables.updateData on projects/shop/datasets/d/tables/t"}},
		{"POST", "/bigquery/v2/projects/shop/datasets/d/tables/t:setIamPolicy", "", []string{"bigquery.tables.setIamPolicy on projects/shop/datasets/d/tables/t"}},
		{"GET", "/bigquery/v2/projects/shop/datasets/d/routines/r", "", []string{"bigquery.routines.get on projects/shop/datasets/d/routines/r"}},
		{"GET", "/bigquery/v2/projects/shop/jobs", "", []string{"bigquery.jobs.list on projects/shop"}},
		{"GET", "/bigquery/v2/projects/shop/jobs/j", "", []string{"bigquery.jobs.get on projects/shop"}},
		{"POST", "/bigquery/v2/projects/shop/jobs/j/cancel", "", []string{"bigquery.jobs.update on projects/shop"}},
		{"GET", "/bigquery/v2/projects/shop/queries/j", "", []string{"bigquery.jobs.get on projects/shop"}},
		{"POST", "/bigquery/v2/projects/shop/jobs",
			`{"configuration":{"query":{"query":"SELECT * FROM ` + "`other.sales.orders`" + ` o JOIN sales.items i ON true","defaultDataset":{"datasetId":"d"}}}}`,
			[]string{"bigquery.jobs.create on projects/shop", "bigquery.tables.getData on projects/other/datasets/sales/tables/orders",
				"bigquery.tables.getData on projects/shop/datasets/sales/tables/items"}},
		{"POST", "/bigquery/v2/projects/shop/jobs",
			`{"configuration":{"load":{"destinationTable":{"datasetId":"d","tableId":"t"}}}}`,
			[]string{"bigquery.jobs.create on projects/shop", "bigquery.tables.updateData on projects/shop/datasets/d/tables/t"}},
		{"POST", "/bigquery/v2/projects/shop/jobs",
			`{"configuration":{"copy":{"sourceTables":[{"datasetId":"d","tableId":"a"}],"destinationTable":{"projectId":"x","datasetId":"d","tableId":"b"}}}}`,
			[]string{"bigquery.jobs.create on projects/shop", "bigquery.tables.getData on projects/shop/datasets/d/tables/a",
				"bigquery.tables.updateData on projects/x/datasets/d/tables/b"}},
		{"POST", "/bigquery/v2/projects/shop/queries", `{"query":"select 1 from d.t"}`,
			[]string{"bigquery.jobs.create on projects/shop", "bigquery.tables.getData on projects/shop/datasets/d/tables/t"}},
		{"POST", "/upload/bigquery/v2/projects/shop/jobs", "", []string{"bigquery.jobs.create on projects/shop"}},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		got, covered := bigqueryRoute(req, []byte(tc.body))
		if !covered || !slices.Equal(perms(got), tc.want) {
			t.Errorf("%s %s: %v (covered %v), want %v", tc.method, tc.path, perms(got), covered, tc.want)
		}
		for _, c := range got {
			if !InCatalog(c.perm) {
				t.Errorf("%s %s: %s isn't in the catalog", tc.method, tc.path, c.perm)
			}
		}
	}
	if got, covered := bigqueryRoute(httptest.NewRequest("GET", "/b/bucket/o/object", nil), nil); covered || got != nil {
		t.Error("the emulator's Cloud Storage calls are covered")
	}
}

func TestQueryTables(t *testing.T) {
	sql := "WITH recent AS (SELECT * FROM `p.d.events`), other AS (SELECT 1) SELECT * FROM recent r JOIN other USING (x) JOIN `q:ds.users` u ON true, d.INFORMATION_SCHEMA.TABLES"
	got := queryTables("job-project", "job-project.dd", sql)
	want := []tableRef{{"p", "d", "events"}, {"q", "ds", "users"}}
	if !slices.Equal(got, want) {
		t.Errorf("tables: %v, want %v", got, want)
	}
}

package firestore

import (
	"slices"
	"strings"
	"testing"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestQueryIndexRules(t *testing.T) {
	field := func(path, op string) string {
		return `{"fieldFilter":{"field":{"fieldPath":"` + path + `"},"op":"` + op + `","value":{"integerValue":"1"}}}`
	}
	order := func(path, direction string) string {
		return `{"field":{"fieldPath":"` + path + `"},"direction":"` + direction + `"}`
	}
	eq := field("status", "EQUAL")
	rng := field("total", "GREATER_THAN")
	arr := field("tags", "ARRAY_CONTAINS")
	desc := order("total", "DESCENDING")
	combine := func(operator string, filters ...string) string {
		return `{"compositeFilter":{"op":"` + operator + `","filters":[` + strings.Join(filters, ",") + `]}}`
	}
	defaults := func(path string) []*adminpb.Index {
		return defaultField("projects/my-project/databases/(default)/collectionGroups/orders/fields/" + path).GetIndexConfig().GetIndexes()
	}
	ready := func(scope adminpb.Index_QueryScope, fields ...*indexField) []*adminpb.Index {
		return []*adminpb.Index{{State: adminpb.Index_READY, QueryScope: scope, Fields: fields}}
	}
	const collection = adminpb.Index_COLLECTION
	tests := []struct {
		name, where, orders string
		group, exempt       bool
		indexes             []*adminpb.Index
		want                []string
	}{
		{name: "unfiltered collection group", group: true},
		{name: "automatic field", where: rng, orders: desc},
		{name: "equality merge", where: combine("AND", eq, field("category", "EQUAL"))},
		{name: "independent disjunctions", where: combine("OR", eq, field("category", "EQUAL"))},
		{name: "equality and order", where: eq, orders: desc, want: []string{"status", "total"}},
		{name: "array and order", where: arr, orders: desc, want: []string{"tags", "total"}},
		{name: "multiple ranges", where: combine("AND", field("year", "LESS_THAN"), rng), want: []string{"total", "year"}},
		{name: "implicit key ordering", orders: desc + "," + order("__name__", "DESCENDING")},
		{name: "reversed key ordering", orders: desc + "," + order("__name__", "ASCENDING"), want: []string{"total", "__name__"}},
		{name: "sorts", orders: desc + "," + order("status", "ASCENDING"), want: []string{"total", "status"}},
		{name: "scope lacks automatic fields", group: true, where: eq, want: []string{"status"}},
		{name: "field exempt", where: eq, exempt: true, want: []string{"status"}},
		{name: "explicit group single-field index", group: true, where: eq,
			indexes: ready(adminpb.Index_COLLECTION_GROUP, orderedField("status", true))},
		{name: "ready composite while single fields exempt", where: eq, orders: desc, exempt: true,
			indexes: ready(collection, orderedField("status", true), orderedField("total", true), orderedField("__name__", true))},
		{name: "equality prefix is unordered", where: combine("AND", eq, field("category", "EQUAL")), orders: desc,
			indexes: ready(collection, orderedField("status", false), orderedField("category", true), orderedField("total", true))},
		{name: "merge equality indexes with shared order", where: combine("AND", eq, field("category", "EQUAL")), orders: desc,
			indexes: append(ready(collection, orderedField("status", false), orderedField("total", true)),
				ready(collection, orderedField("category", false), orderedField("total", true))...)},
		{name: "wrong direction", where: eq, orders: desc, want: []string{"status", "total"},
			indexes: ready(collection, orderedField("status", false), orderedField("total", false))},
		{name: "wrong scope", group: true, where: eq, orders: desc, want: []string{"status", "total"},
			indexes: ready(collection, orderedField("status", false), orderedField("total", true))},
		{name: "still creating", where: eq, orders: desc, want: []string{"status", "total"},
			indexes: []*adminpb.Index{{State: adminpb.Index_CREATING, QueryScope: collection,
				Fields: []*indexField{orderedField("status", false), orderedField("total", true)}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			from := `{"collectionId":"orders"}`
			if tt.group {
				from = `{"collectionId":"orders","allDescendants":true}`
			}
			where := tt.where
			if where == "" {
				where = "null"
			}
			raw := `{"from":[` + from + `],"where":` + where + `,"orderBy":[` + tt.orders + `]}`
			query := &pb.StructuredQuery{}
			if err := protojson.Unmarshal([]byte(raw), query); err != nil {
				t.Fatal(err)
			}
			got := missingIndex(query, tt.indexes, func(path string) []*adminpb.Index {
				if tt.exempt {
					return nil
				}
				return defaults(path)
			})
			var fields []string
			for _, f := range got.GetFields() {
				fields = append(fields, f.GetFieldPath())
			}
			if !slices.Equal(fields, tt.want) {
				t.Fatalf("missing index = %v, want fields %v", got, tt.want)
			}
		})
	}
}

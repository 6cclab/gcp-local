package datastore

import (
	"slices"
	"strings"
	"testing"

	pb "cloud.google.com/go/datastore/apiv1/datastorepb"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestDatastoreIndexRules(t *testing.T) {
	filter := func(name, operator string) string {
		return `{"propertyFilter":{"property":{"name":"` + name + `"},"op":"` + operator + `","value":{"integerValue":"1"}}}`
	}
	tests := []struct {
		name    string
		filters []string
		order   string
		want    []string
	}{
		{name: "single range", filters: []string{filter("total", "LESS_THAN")}},
		{name: "merged equalities", filters: []string{filter("status", "EQUAL"), filter("priority", "EQUAL")}},
		{name: "equality and order", filters: []string{filter("status", "EQUAL")}, order: "total", want: []string{"status", "total"}},
		{name: "range and equality", filters: []string{filter("status", "EQUAL"), filter("total", "LESS_THAN")}, want: []string{"status", "total"}},
		{name: "ancestor and order", filters: []string{filter("__key__", "HAS_ANCESTOR")}, order: "total", want: []string{"total"}},
		{name: "order on equality field", filters: []string{filter("status", "EQUAL")}, order: "status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			order := ""
			if tt.order != "" {
				order = `{"property":{"name":"` + tt.order + `"},"direction":"DESCENDING"}`
			}
			q := &pb.Query{}
			raw := `{"kind":[{"name":"Order"}],"filter":{"compositeFilter":{"op":"AND","filters":[` +
				strings.Join(tt.filters, ",") + `]}},"order":[` + order + `]}`
			if err := protojson.Unmarshal([]byte(raw), q); err != nil {
				t.Fatal(err)
			}
			var fields []string
			for _, r := range queryIndexes(q) {
				for _, p := range r.index.GetProperties() {
					fields = append(fields, p.GetName())
				}
			}
			if !slices.Equal(tt.want, fields) {
				t.Fatalf("missing fields %v, want %v", fields, tt.want)
			}
		})
	}
}

package bigtable

import (
	"bytes"
	"testing"

	admin "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAuthorizedViewSubset(t *testing.T) {
	v := subset{&admin.AuthorizedView_SubsetView{
		RowPrefixes: [][]byte{[]byte("shop#"), {255}},
		FamilySubsets: map[string]*admin.AuthorizedView_FamilySubsets{
			"data": {Qualifiers: [][]byte{[]byte("exact")}, QualifierPrefixes: [][]byte{[]byte("stat")}},
			"all":  {QualifierPrefixes: [][]byte{nil}},
		},
	}}
	for _, test := range []struct {
		key, family, qualifier string
		allowed                bool
	}{
		{"shop#1", "data", "status", true},
		{"shop#1", "data", "exact", true},
		{"shop#1", "data", "exactly", false},
		{"shop#1", "data", "private", false},
		{"other#1", "data", "status", false},
		{"\xff\x00", "all", "\xff", true},
	} {
		err := v.mutations([]byte(test.key), []*pb.Mutation{{Mutation: &pb.Mutation_SetCell_{SetCell: &pb.Mutation_SetCell{
			FamilyName: test.family, ColumnQualifier: []byte(test.qualifier),
		}}}})
		if test.allowed && err != nil || !test.allowed && status.Code(err) != codes.PermissionDenied {
			t.Errorf("mutation at %q:%s:%q = %v", test.key, test.family, test.qualifier, err)
		}
	}
	rows, err := v.rows(nil)
	if err != nil || len(rows.GetRowRanges()) != 2 || !bytes.Equal(rows.RowRanges[0].GetEndKeyOpen(), []byte("shop$")) || rows.RowRanges[1].GetEndKey() != nil {
		t.Fatalf("unbounded scan ranges: %v, %v", rows, err)
	}
	if !v.coversRange(prefixRange([]byte("shop#"))) || v.coversRange(prefixRange([]byte("shop"))) {
		t.Fatal("range coverage does not match the authorized prefix")
	}
}

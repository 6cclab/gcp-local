package bigtable

import (
	"bytes"
	"slices"

	admin "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type subset struct {
	*admin.AuthorizedView_SubsetView
}

func deniedView() error {
	return status.Error(codes.PermissionDenied, "The request targets data outside the authorized view.")
}

func hasPrefix(value []byte, prefixes [][]byte) bool {
	return slices.ContainsFunc(prefixes, func(prefix []byte) bool { return bytes.HasPrefix(value, prefix) })
}

func (v subset) row(key []byte) bool { return hasPrefix(key, v.GetRowPrefixes()) }

func (v subset) column(family string, qualifier []byte) bool {
	f := v.GetFamilySubsets()[family]
	return slices.ContainsFunc(f.GetQualifiers(), func(q []byte) bool { return bytes.Equal(q, qualifier) }) ||
		hasPrefix(qualifier, f.GetQualifierPrefixes())
}

func (v subset) family(family string) bool {
	return hasPrefix(nil, v.GetFamilySubsets()[family].GetQualifierPrefixes())
}

// prefixEnd is the first key outside the prefix, or nil for an open end.
func prefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 255 {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

func prefixRange(prefix []byte) *pb.RowRange {
	r := &pb.RowRange{StartKey: &pb.RowRange_StartKeyClosed{StartKeyClosed: prefix}}
	if end := prefixEnd(prefix); end != nil {
		r.EndKey = &pb.RowRange_EndKeyOpen{EndKeyOpen: end}
	}
	return r
}

func (v subset) coversRange(r *pb.RowRange) bool {
	start := r.GetStartKeyClosed()
	if open, ok := r.GetStartKey().(*pb.RowRange_StartKeyOpen); ok {
		start = append(bytes.Clone(open.StartKeyOpen), 0)
	}
	for _, prefix := range v.GetRowPrefixes() {
		if !bytes.HasPrefix(start, prefix) {
			continue
		}
		end := prefixEnd(prefix)
		if end == nil {
			return true
		}
		switch bound := r.GetEndKey().(type) {
		case *pb.RowRange_EndKeyClosed:
			if bytes.Compare(bound.EndKeyClosed, end) < 0 {
				return true
			}
		case *pb.RowRange_EndKeyOpen:
			if bytes.Compare(bound.EndKeyOpen, end) <= 0 {
				return true
			}
		}
	}
	return false
}

func (v subset) rows(rows *pb.RowSet) (*pb.RowSet, error) {
	ranges := rows.GetRowRanges()
	allRows := len(ranges) == 0 || len(ranges) == 1 &&
		len(ranges[0].GetStartKeyClosed()) == 0 && ranges[0].GetStartKeyOpen() == nil &&
		ranges[0].GetEndKey() == nil
	if len(rows.GetRowKeys()) == 0 && allRows {
		result := &pb.RowSet{}
		for _, prefix := range v.GetRowPrefixes() {
			result.RowRanges = append(result.RowRanges, prefixRange(prefix))
		}
		return result, nil
	}
	for _, key := range rows.GetRowKeys() {
		if !v.row(key) {
			return nil, deniedView()
		}
	}
	for _, r := range rows.GetRowRanges() {
		if !v.coversRange(r) {
			return nil, deniedView()
		}
	}
	return rows, nil
}

func (v subset) filter(user *pb.RowFilter) *pb.RowFilter {
	var allowed []*pb.RowFilter
	for family, subsets := range v.GetFamilySubsets() {
		qualifiers := slices.Clone(subsets.GetQualifiers())
		slices.SortFunc(qualifiers, bytes.Compare)
		for _, qualifier := range slices.CompactFunc(qualifiers, bytes.Equal) {
			if hasPrefix(qualifier, subsets.GetQualifierPrefixes()) {
				continue
			}
			allowed = append(allowed, columnRange(&pb.ColumnRange{
				FamilyName: family, StartQualifier: &pb.ColumnRange_StartQualifierClosed{StartQualifierClosed: qualifier},
				EndQualifier: &pb.ColumnRange_EndQualifierClosed{EndQualifierClosed: qualifier},
			}))
		}
		prefixes := slices.Clone(subsets.GetQualifierPrefixes())
		slices.SortFunc(prefixes, bytes.Compare)
		var disjoint [][]byte
		for _, prefix := range prefixes {
			if len(disjoint) > 0 && bytes.HasPrefix(prefix, disjoint[len(disjoint)-1]) {
				continue
			}
			disjoint = append(disjoint, prefix)
			r := &pb.ColumnRange{FamilyName: family, StartQualifier: &pb.ColumnRange_StartQualifierClosed{StartQualifierClosed: prefix}}
			if end := prefixEnd(prefix); end != nil {
				r.EndQualifier = &pb.ColumnRange_EndQualifierOpen{EndQualifierOpen: end}
			}
			allowed = append(allowed, columnRange(r))
		}
	}
	if len(allowed) == 0 {
		return &pb.RowFilter{Filter: &pb.RowFilter_BlockAllFilter{BlockAllFilter: true}}
	}
	// The ranges are disjoint, so interleaving them cannot duplicate cells.
	filter := allowed[0]
	if len(allowed) > 1 {
		filter = &pb.RowFilter{Filter: &pb.RowFilter_Interleave_{Interleave: &pb.RowFilter_Interleave{Filters: allowed}}}
	}
	if user == nil {
		return filter
	}
	return &pb.RowFilter{Filter: &pb.RowFilter_Chain_{Chain: &pb.RowFilter_Chain{Filters: []*pb.RowFilter{filter, user}}}}
}

func columnRange(r *pb.ColumnRange) *pb.RowFilter {
	return &pb.RowFilter{Filter: &pb.RowFilter_ColumnRangeFilter{ColumnRangeFilter: r}}
}

func (v subset) mutations(key []byte, mutations []*pb.Mutation) error {
	if !v.row(key) {
		return deniedView()
	}
	for _, m := range mutations {
		allowed := false
		switch x := m.GetMutation().(type) {
		case *pb.Mutation_SetCell_:
			allowed = v.column(x.SetCell.GetFamilyName(), x.SetCell.GetColumnQualifier())
		case *pb.Mutation_DeleteFromColumn_:
			allowed = v.column(x.DeleteFromColumn.GetFamilyName(), x.DeleteFromColumn.GetColumnQualifier())
		case *pb.Mutation_DeleteFromFamily_:
			allowed = v.family(x.DeleteFromFamily.GetFamilyName())
		}
		if !allowed {
			return deniedView()
		}
	}
	return nil
}

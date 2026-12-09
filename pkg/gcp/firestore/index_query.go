package firestore

import (
	"encoding/base64"
	"net/http"
	"slices"
	"sort"
	"strings"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type indexField = adminpb.Index_IndexField

type indexRequirement struct {
	equalities []string
	ordered    []*indexField
	merge      bool
}

func orderedField(path string, descending bool) *indexField {
	order := adminpb.Index_IndexField_ASCENDING
	if descending {
		order = adminpb.Index_IndexField_DESCENDING
	}
	return &indexField{FieldPath: path, ValueMode: &adminpb.Index_IndexField_Order_{Order: order}}
}

// filterBranches expands OR filters independently so an OR on two fields
// doesn't incorrectly require an index containing both fields.
func filterBranches(f *pb.StructuredQuery_Filter) [][]*pb.StructuredQuery_Filter {
	if f == nil {
		return [][]*pb.StructuredQuery_Filter{nil}
	}
	c := f.GetCompositeFilter()
	if c == nil {
		return [][]*pb.StructuredQuery_Filter{{f}}
	}
	var branches [][]*pb.StructuredQuery_Filter
	if c.GetOp() != pb.StructuredQuery_CompositeFilter_OR {
		branches = append(branches, nil)
	}
	for _, child := range c.GetFilters() {
		next := filterBranches(child)
		if c.GetOp() == pb.StructuredQuery_CompositeFilter_OR {
			branches = append(branches, next...)
		} else {
			var product [][]*pb.StructuredQuery_Filter
			for _, left := range branches {
				for _, right := range next {
					both := append(append([]*pb.StructuredQuery_Filter(nil), left...), right...)
					product = append(product, both)
					if len(product) > 30 {
						return nil
					}
				}
			}
			branches = product
		}
		if len(branches) > 30 {
			return nil
		}
	}
	return branches
}

func queryIndexes(q *pb.StructuredQuery, aggregateFields []string) []indexRequirement {
	var requirements []indexRequirement
	for _, branch := range filterBranches(q.GetWhere()) {
		requirement := indexRequirement{merge: true}
		equalities, ranges := map[string]bool{}, map[string]bool{}
		for _, f := range branch {
			if p := f.GetFieldFilter(); p != nil {
				path := p.GetField().GetFieldPath()
				switch p.GetOp() {
				case pb.StructuredQuery_FieldFilter_EQUAL, pb.StructuredQuery_FieldFilter_IN:
					equalities[path] = true
				case pb.StructuredQuery_FieldFilter_ARRAY_CONTAINS, pb.StructuredQuery_FieldFilter_ARRAY_CONTAINS_ANY:
					requirement.ordered = append(requirement.ordered, &indexField{FieldPath: path, ValueMode: &adminpb.Index_IndexField_ArrayConfig_{ArrayConfig: adminpb.Index_IndexField_CONTAINS}})
				default:
					ranges[path] = true
				}
			}
			if u := f.GetUnaryFilter(); u != nil {
				switch u.GetOp() {
				case pb.StructuredQuery_UnaryFilter_IS_NULL, pb.StructuredQuery_UnaryFilter_IS_NAN:
					equalities[u.GetField().GetFieldPath()] = true
				default:
					ranges[u.GetField().GetFieldPath()] = true
				}
			}
		}
		delete(equalities, "__name__")
		delete(ranges, "__name__")
		requirement.merge = len(ranges) == 0 && len(requirement.ordered) == 0 && len(aggregateFields) == 0
		for path := range equalities {
			requirement.equalities = append(requirement.equalities, path)
		}
		sort.Strings(requirement.equalities)
		var keyOrder *indexField
		descending := false
		for _, order := range q.GetOrderBy() {
			path := order.GetField().GetFieldPath()
			if equalities[path] {
				continue
			}
			descending = order.GetDirection() == pb.StructuredQuery_DESCENDING
			field := orderedField(path, descending)
			if path == "__name__" {
				keyOrder = field
				continue
			}
			delete(ranges, path)
			requirement.ordered = append(requirement.ordered, field)
		}
		var implicit []string
		for path := range ranges {
			implicit = append(implicit, path)
		}
		sort.Strings(implicit)
		for _, path := range implicit {
			requirement.ordered = append(requirement.ordered, orderedField(path, descending))
		}
		for _, path := range aggregateFields {
			if !equalities[path] && !slices.ContainsFunc(requirement.ordered, func(f *indexField) bool { return f.GetFieldPath() == path }) {
				requirement.ordered = append(requirement.ordered, orderedField(path, descending))
			}
		}
		if keyOrder != nil && len(requirement.fields()) > 0 {
			// The document key is implicit at the end of an index in
			// the same direction as its last ordered field.
			dir := adminpb.Index_IndexField_ASCENDING
			for _, field := range requirement.ordered {
				if field.GetOrder() != adminpb.Index_IndexField_ORDER_UNSPECIFIED {
					dir = field.GetOrder()
				}
			}
			if keyOrder.GetOrder() != dir {
				requirement.ordered = append(requirement.ordered, keyOrder)
			}
		}
		requirements = append(requirements, requirement)
	}
	return requirements
}

func (r indexRequirement) fields() []*indexField {
	fields := make([]*indexField, 0, len(r.equalities)+len(r.ordered))
	for _, path := range r.equalities {
		fields = append(fields, orderedField(path, false))
	}
	return append(fields, r.ordered...)
}

func (r indexRequirement) matches(fields []*indexField) bool {
	if len(r.ordered) == 0 || r.ordered[len(r.ordered)-1].GetFieldPath() != "__name__" {
		if len(fields) > 0 && fields[len(fields)-1].GetFieldPath() == "__name__" {
			fields = fields[:len(fields)-1]
		}
	}
	if len(fields) != len(r.equalities)+len(r.ordered) {
		return false
	}
	seen := make(map[string]bool, len(r.equalities))
	for _, f := range fields[:len(r.equalities)] {
		i := sort.SearchStrings(r.equalities, f.GetFieldPath())
		if i == len(r.equalities) || r.equalities[i] != f.GetFieldPath() || seen[f.GetFieldPath()] || f.GetOrder() == adminpb.Index_IndexField_ORDER_UNSPECIFIED {
			return false
		}
		seen[f.GetFieldPath()] = true
	}
	for i, f := range r.ordered {
		if !proto.Equal(fields[len(r.equalities)+i], f) {
			return false
		}
	}
	return true
}

func missingIndex(q *pb.StructuredQuery, indexes []*adminpb.Index, single func(string) []*adminpb.Index, aggregateFields ...string) *adminpb.Index {
	scope := adminpb.Index_COLLECTION
	if len(q.GetFrom()) != 1 {
		return nil
	}
	if q.GetFrom()[0].GetAllDescendants() {
		scope = adminpb.Index_COLLECTION_GROUP
	}
	var ready []*adminpb.Index
	for _, idx := range indexes {
		if idx.GetState() == adminpb.Index_READY && idx.GetQueryScope() == scope && idx.GetApiScope() == adminpb.Index_ANY_API {
			ready = append(ready, idx)
		}
	}
	for _, r := range queryIndexes(q, aggregateFields) {
		fields := r.fields()
		if len(fields) == 0 || slices.ContainsFunc(ready, func(idx *adminpb.Index) bool { return r.matches(idx.GetFields()) }) {
			continue
		}
		// Single-field indexes may supply a lone constraint or merge
		// independent equality predicates (including array membership).
		if len(fields) == 1 || len(r.ordered) == 0 ||
			len(r.ordered) == 1 && r.ordered[0].GetArrayConfig() == adminpb.Index_IndexField_CONTAINS {
			available := true
			for _, f := range fields {
				equality := slices.Contains(r.equalities, f.GetFieldPath())
				indexed := slices.ContainsFunc(single(f.GetFieldPath()), func(idx *adminpb.Index) bool {
					return matchesSingle(idx, scope, f, equality)
				}) || slices.ContainsFunc(ready, func(idx *adminpb.Index) bool {
					return matchesSingle(idx, scope, f, equality) && idx.GetFields()[0].GetFieldPath() == f.GetFieldPath()
				})
				available = available && indexed
			}
			if available {
				continue
			}
		}
		// Firestore can merge several equality indexes when they share the
		// query's sort order. A range or an array filter isn't a sort-only
		// suffix, so it still needs its composite index.
		if len(r.equalities) > 1 && len(r.ordered) > 0 && r.merge && mergesEqualities(r, ready) {
			continue
		}
		// A fixed field value can be read from either direction of its
		// single-field index, including an explicit order by the key.
		if len(r.equalities) == 1 && len(r.ordered) == 1 && r.ordered[0].GetFieldPath() == "__name__" {
			field := orderedField(r.equalities[0], r.ordered[0].GetOrder() == adminpb.Index_IndexField_DESCENDING)
			if slices.ContainsFunc(single(field.GetFieldPath()), func(idx *adminpb.Index) bool { return matchesSingle(idx, scope, field, false) }) {
				continue
			}
		}
		return &adminpb.Index{QueryScope: scope, Fields: fields}
	}
	return nil
}

func matchesSingle(idx *adminpb.Index, scope adminpb.Index_QueryScope, f *indexField, equality bool) bool {
	if idx.GetQueryScope() != scope || idx.GetState() != adminpb.Index_READY {
		return false
	}
	fields := idx.GetFields()
	if len(fields) == 2 && fields[1].GetFieldPath() == "__name__" {
		fields = fields[:1]
	}
	if len(fields) != 1 {
		return false
	}
	mode := fields[0]
	return mode.GetArrayConfig() == f.GetArrayConfig() && (mode.GetOrder() == f.GetOrder() ||
		equality && mode.GetOrder() != adminpb.Index_IndexField_ORDER_UNSPECIFIED)
}

func mergesEqualities(r indexRequirement, indexes []*adminpb.Index) bool {
	covered := map[string]bool{}
	for _, idx := range indexes {
		fields := idx.GetFields()
		eqs := len(fields) - len(r.ordered)
		if eqs > 0 && fields[len(fields)-1].GetFieldPath() == "__name__" && r.ordered[len(r.ordered)-1].GetFieldPath() != "__name__" {
			eqs--
		}
		if eqs < 1 || eqs >= len(r.equalities) {
			continue
		}
		subset := make([]string, 0, eqs)
		for _, field := range fields[:eqs] {
			if slices.Contains(r.equalities, field.GetFieldPath()) {
				subset = append(subset, field.GetFieldPath())
			}
		}
		sort.Strings(subset)
		partial := indexRequirement{equalities: subset, ordered: r.ordered}
		if len(subset) == eqs && partial.matches(fields) {
			for _, field := range subset {
				covered[field] = true
			}
		}
	}
	return len(covered) == len(r.equalities)
}

func (s *Service) checkQuery(req *http.Request) (string, error) {
	var query *pb.StructuredQuery
	var parent string
	var aggregate []string
	switch req.URL.Path[strings.LastIndexAny(req.URL.Path, "/:")+1:] {
	case "RunQuery", "runQuery":
		r := &pb.RunQueryRequest{}
		if err := gcplocal.ReadUnary(req, isGRPC(req), r); err != nil {
			return "", status.Error(codes.InvalidArgument, err.Error())
		}
		query, parent = r.GetStructuredQuery(), r.GetParent()
	case "RunAggregationQuery", "runAggregationQuery":
		r := &pb.RunAggregationQueryRequest{}
		if err := gcplocal.ReadUnary(req, isGRPC(req), r); err != nil {
			return "", status.Error(codes.InvalidArgument, err.Error())
		}
		aggregation := r.GetStructuredAggregationQuery()
		query, parent = aggregation.GetStructuredQuery(), r.GetParent()
		for _, a := range aggregation.GetAggregations() {
			for _, field := range []string{a.GetSum().GetField().GetFieldPath(), a.GetAvg().GetField().GetFieldPath()} {
				if field != "" && !slices.Contains(aggregate, field) {
					aggregate = append(aggregate, field)
				}
			}
		}
	default:
		return "", nil
	}
	database := databaseOf(parent)
	if !isGRPC(req) {
		database, _ = requestDatabase(req)
	}
	if s.opts.SkipIndexChecks || len(query.GetFrom()) != 1 {
		return database, nil
	}
	project, err := parseDatabase(database)
	if err != nil {
		return database, err
	}
	group := database + "/collectionGroups/" + query.GetFrom()[0].GetCollectionId()
	idx, err := s.queryIndex(group, project, query, aggregate)
	if err != nil || idx == nil {
		return database, err
	}
	return database, status.Errorf(codes.FailedPrecondition, "The query requires an index. You can create it here: %s", indexLink(project, group, idx))
}

func (s *Service) queryIndex(group, project string, query *pb.StructuredQuery, aggregate []string) (*adminpb.Index, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	indexes, err := list(db, "fs_indexes", group+"/indexes/", func() *adminpb.Index { return &adminpb.Index{} })
	if err != nil {
		return nil, err
	}
	database, _, _ := strings.Cut(group, "/collectionGroups/")
	fields, err := list(db, "fs_fields", database+"/collectionGroups/", func() *adminpb.Field { return &adminpb.Field{} })
	if err != nil {
		return nil, err
	}
	configs := make(map[string]*adminpb.Field_IndexConfig, len(fields))
	for _, f := range fields {
		if c := f.GetIndexConfig(); c != nil && !c.GetUsesAncestorConfig() {
			configs[f.GetName()] = c
		}
	}
	return missingIndex(query, indexes, func(path string) []*adminpb.Index {
		for _, field := range fieldAncestors(path) {
			if c := configs[group+"/fields/"+field]; c != nil {
				return c.GetIndexes()
			}
		}
		for _, name := range []string{group + "/fields/*", database + "/collectionGroups/__default__/fields/*"} {
			if c := configs[name]; c != nil {
				return c.GetIndexes()
			}
		}
		return defaultField(group + "/fields/" + path).GetIndexConfig().GetIndexes()
	}, aggregate...), nil
}

// fieldAncestors returns a field and its map parents, most specific first.
func fieldAncestors(path string) []string {
	var names []string
	var quoted, escaped bool
	for i, c := range path {
		switch {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '`':
			quoted = !quoted
		case !quoted && c == '.':
			names = append(names, path[:i])
		}
	}
	names = append(names, path)
	slices.Reverse(names)
	return names
}

// The console's create_composite parameter is a base64-encoded Index proto.
func indexLink(project, group string, idx *adminpb.Index) string {
	idx.Name = group + "/indexes/_"
	b, _ := proto.Marshal(idx)
	return "https://console.firebase.google.com/v1/r/project/" + project + "/firestore/indexes?create_composite=" + base64.RawURLEncoding.EncodeToString(b)
}

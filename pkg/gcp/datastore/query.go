package datastore

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"cloud.google.com/go/datastore/admin/apiv1/adminpb"
	pb "cloud.google.com/go/datastore/apiv1/datastorepb"
	fsadmin "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

type indexRequirement struct {
	index      *adminpb.Index
	equalities int
}

func filterBranches(f *pb.Filter) [][]*pb.PropertyFilter {
	if f == nil {
		return [][]*pb.PropertyFilter{nil}
	}
	if p := f.GetPropertyFilter(); p != nil {
		return [][]*pb.PropertyFilter{{p}}
	}
	c := f.GetCompositeFilter()
	or := c.GetOp() == pb.CompositeFilter_OR
	var branches [][]*pb.PropertyFilter
	if !or {
		branches = append(branches, nil)
	}
	for _, sub := range c.GetFilters() {
		next := filterBranches(sub)
		if or {
			branches = append(branches, next...)
		} else {
			var product [][]*pb.PropertyFilter
			for _, left := range branches {
				for _, right := range next {
					product = append(product, append(slices.Clone(left), right...))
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

func queryIndexes(q *pb.Query) []indexRequirement {
	if len(q.GetKind()) != 1 || strings.HasPrefix(q.GetKind()[0].GetName(), "__") {
		return nil
	}
	var required []indexRequirement
	for _, f := range filterBranches(q.GetFilter()) {
		r := branchIndex(q, f)
		if r.index != nil {
			required = append(required, r)
		}
	}
	return required
}

func branchIndex(q *pb.Query, filters []*pb.PropertyFilter) indexRequirement {
	idx := &adminpb.Index{Kind: q.GetKind()[0].GetName(), Ancestor: adminpb.Index_NONE}
	eq, ranges, projected := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, filter := range filters {
		path := filter.GetProperty().GetName()
		switch filter.GetOp() {
		case pb.PropertyFilter_HAS_ANCESTOR:
			idx.Ancestor = adminpb.Index_ALL_ANCESTORS
		case pb.PropertyFilter_EQUAL, pb.PropertyFilter_IN:
			if path != "__key__" {
				eq[path] = true
			}
		default:
			if path != "__key__" {
				ranges[path] = true
			}
		}
	}
	var equality []string
	for field := range eq {
		equality = append(equality, field)
	}
	sort.Strings(equality)
	direction := adminpb.Index_ASCENDING
	appendField := func(name string, dir adminpb.Index_Direction) {
		idx.Properties = append(idx.Properties, &adminpb.Index_IndexedProperty{Name: name, Direction: dir})
		delete(ranges, name)
	}
	for _, field := range equality {
		appendField(field, direction)
	}
	var keyDescending bool
	for _, order := range q.GetOrder() {
		field := order.GetProperty().GetName()
		if eq[field] {
			continue
		}
		direction = adminpb.Index_ASCENDING
		if order.GetDirection() == pb.PropertyOrder_DESCENDING {
			direction = adminpb.Index_DESCENDING
		}
		if field == "__key__" {
			keyDescending = direction == adminpb.Index_DESCENDING
			continue
		}
		appendField(field, direction)
		projected[field] = true
	}
	var implicit []string
	for field := range ranges {
		implicit = append(implicit, field)
	}
	sort.Strings(implicit)
	for _, field := range implicit {
		appendField(field, direction)
		projected[field] = true
	}
	var extra []string
	for _, p := range q.GetProjection() {
		field := p.GetProperty().GetName()
		if field != "__key__" && !eq[field] && !projected[field] {
			extra = append(extra, field)
			projected[field] = true
		}
	}
	for _, field := range extra {
		appendField(field, adminpb.Index_ASCENDING)
	}
	ordering := len(idx.Properties) - len(eq)
	ancestor := idx.Ancestor == adminpb.Index_ALL_ANCESTORS
	// Built-in indexes can merge equality filters. An ancestor combined
	// with a range or a sort on a property requires an ancestor index.
	if keyDescending && len(idx.Properties) > 0 {
		appendField("__key__", adminpb.Index_DESCENDING)
	} else if ordering == 0 || ordering == 1 && len(eq) == 0 && !ancestor {
		return indexRequirement{}
	}
	return indexRequirement{index: idx, equalities: len(eq)}
}

func (r indexRequirement) matches(idx *adminpb.Index) bool {
	if idx.GetState() != adminpb.Index_READY || idx.GetKind() != r.index.Kind || idx.GetAncestor() != r.index.Ancestor {
		return false
	}
	props, want := idx.GetProperties(), r.index.GetProperties()
	if len(props) != len(want) {
		return false
	}
	gotEq := make([]string, 0, r.equalities)
	for i := 0; i < r.equalities; i++ {
		gotEq = append(gotEq, props[i].GetName())
	}
	sort.Strings(gotEq)
	for i, prop := range want {
		if i < r.equalities {
			if gotEq[i] != prop.GetName() {
				return false
			}
		} else if props[i].GetName() != prop.GetName() || props[i].GetDirection() != prop.GetDirection() {
			return false
		}
	}
	return true
}

type queryRequest struct {
	dbID        string
	project     string
	query       *pb.Query
	gql         bool
	aggregation bool
}

func readQuery(req *http.Request) (queryRequest, error) {
	var q queryRequest
	switch req.URL.Path[strings.LastIndexAny(req.URL.Path, "/:")+1:] {
	case "RunQuery", "runQuery":
		r := &pb.RunQueryRequest{}
		if err := gcplocal.ReadUnary(req, isGRPC(req), r); err != nil {
			return q, status.Error(codes.InvalidArgument, err.Error())
		}
		q = queryRequest{project: r.GetProjectId(), dbID: r.GetDatabaseId(), query: r.GetQuery(), gql: r.GetGqlQuery() != nil}
	case "RunAggregationQuery", "runAggregationQuery":
		r := &pb.RunAggregationQueryRequest{}
		if err := gcplocal.ReadUnary(req, isGRPC(req), r); err != nil {
			return q, status.Error(codes.InvalidArgument, err.Error())
		}
		q = queryRequest{project: r.GetProjectId(), dbID: r.GetDatabaseId(),
			query: aggregationIndexQuery(r.GetAggregationQuery()), gql: r.GetGqlQuery() != nil, aggregation: true}
	}
	if !isGRPC(req) {
		q.project, _ = requestProject(req)
	}
	return q, nil
}

func aggregationIndexQuery(aggregation *pb.AggregationQuery) *pb.Query {
	query := aggregation.GetNestedQuery()
	if query == nil {
		return nil
	}
	for _, a := range aggregation.GetAggregations() {
		for _, property := range []*pb.PropertyReference{a.GetSum().GetProperty(), a.GetAvg().GetProperty()} {
			if property != nil {
				query.Projection = append(query.Projection, &pb.Projection{Property: property})
			}
		}
	}
	return query
}

func (s *Service) checkQuery(q queryRequest) error {
	if s.opts.SkipIndexChecks || q.query == nil {
		return nil
	}
	required := queryIndexes(q.query)
	if len(required) == 0 {
		return nil
	}
	var existing []*adminpb.Index
	if q.dbID == "" || q.dbID == "(default)" {
		s.mu.Lock()
		db, err := s.db(q.project)
		if err == nil {
			existing, err = listIndexes(db)
		}
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	if s.opts.Events != nil {
		dbID := q.dbID
		if dbID == "" {
			dbID = "(default)"
		}
		parent := "projects/" + q.project + "/databases/" + dbID + "/collectionGroups/" + required[0].index.Kind
		indexes, err := s.opts.Events.ListIndexes(context.Background(), &fsadmin.ListIndexesRequest{Parent: parent})
		if err != nil {
			return err
		}
		for _, idx := range indexes.GetIndexes() {
			if index := datastoreIndex(required[0].index.Kind, idx); index != nil {
				existing = append(existing, index)
			}
		}
	}
	for _, r := range required {
		if slices.ContainsFunc(existing, r.matches) {
			continue
		}
		return status.Errorf(codes.FailedPrecondition,
			"no matching index found. You can create it here: %s\nThe suggested index for this query is:\n%s", createIndexLink(q.project, r.index), indexYAML(r.index))
	}
	return nil
}

func datastoreIndex(kind string, idx *fsadmin.Index) *adminpb.Index {
	if idx.GetState() != fsadmin.Index_READY || idx.GetApiScope() != fsadmin.Index_DATASTORE_MODE_API {
		return nil
	}
	result := &adminpb.Index{Kind: kind, State: adminpb.Index_READY, Ancestor: adminpb.Index_NONE}
	if idx.GetQueryScope() == fsadmin.Index_COLLECTION_RECURSIVE {
		result.Ancestor = adminpb.Index_ALL_ANCESTORS
	}
	for _, f := range idx.GetFields() {
		if f.GetOrder() == fsadmin.Index_IndexField_ORDER_UNSPECIFIED {
			return nil
		}
		name := f.GetFieldPath()
		direction := adminpb.Index_ASCENDING
		if f.GetOrder() == fsadmin.Index_IndexField_DESCENDING {
			direction = adminpb.Index_DESCENDING
		}
		if name == "__name__" {
			continue
		}
		result.Properties = append(result.Properties, &adminpb.Index_IndexedProperty{Name: name, Direction: direction})
	}
	return result
}

func indexYAML(idx *adminpb.Index) string {
	var b strings.Builder
	fmt.Fprintf(&b, "indexes:\n- kind: %s\n", idx.GetKind())
	if idx.GetAncestor() == adminpb.Index_ALL_ANCESTORS {
		b.WriteString("  ancestor: yes\n")
	}
	b.WriteString("  properties:\n")
	for _, p := range idx.GetProperties() {
		fmt.Fprintf(&b, "  - name: %s\n", p.GetName())
		if p.GetDirection() == adminpb.Index_DESCENDING {
			b.WriteString("    direction: desc\n")
		}
	}
	return b.String()
}

func createIndexLink(project string, idx *adminpb.Index) string {
	return "https://console.cloud.google.com/datastore/indexes?project=" + project +
		"&create_index=" + base64.RawURLEncoding.EncodeToString([]byte(indexYAML(idx)))
}

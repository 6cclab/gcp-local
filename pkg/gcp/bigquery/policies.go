package bigquery

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/bqauth"
	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
	bq "google.golang.org/api/bigquery/v2"
)

const policiesMigration = `
CREATE TABLE bigquery_row_policies (
 resource TEXT PRIMARY KEY,
 policy BLOB NOT NULL
);
`

var policyID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,255}$`)

func invalid(message string) error { return &apiError{http.StatusBadRequest, "invalid", message} }
func denied(message string) error  { return &apiError{http.StatusForbidden, "accessDenied", message} }

func rowPolicies(ctx context.Context, db *sql.DB, prefix string) ([]bq.RowAccessPolicy, error) {
	rows, err := db.QueryContext(ctx, `SELECT policy FROM bigquery_row_policies WHERE substr(resource,1,length(?))=? ORDER BY resource`, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bq.RowAccessPolicy{}
	for rows.Next() {
		var data []byte
		var policy bq.RowAccessPolicy
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &policy); err != nil {
			return nil, err
		}
		out = append(out, policy)
	}
	return out, rows.Err()
}

func policyPredicate(policies []bq.RowAccessPolicy, matches func(string) bool) (string, bool) {
	var predicates []string
	for _, policy := range policies {
		for _, member := range policy.Grantees {
			if matches(member) {
				predicate := policy.FilterPredicate
				if strings.ContainsAny(predicate, "#-") {
					predicate += "\n"
				}
				predicates = append(predicates, "("+predicate+")")
				break
			}
		}
	}
	return strings.Join(predicates, " OR "), len(policies) != 0 && len(predicates) == 0
}

// rewritePolicyReads wraps direct table sources with their applicable predicates.
func rewritePolicyReads(sql, project, defaultProject, dataset string, predicate func(bqsql.Table) (string, error)) (string, error) {
	return rewritePolicyReadsWithSource(sql, project, defaultProject, dataset, func(table bqsql.Table) (string, error) {
		filter, err := predicate(table)
		if err != nil || filter == "" {
			return "", err
		}
		return filteredSource(table, filter), nil
	})
}

func rewritePolicyReadsWithSource(sql, project, defaultProject, dataset string, lookup func(bqsql.Table) (string, error)) (string, error) {
	return bqsql.Rewrite(sql, bqsql.References(sql, project, defaultProject, dataset), lookup)
}

func filteredSource(table bqsql.Table, filter string) string {
	if filter == "" {
		return ""
	}
	return "(SELECT * FROM " + table.SQL() + " WHERE " + filter + ")"
}

func (s *Service) rowPredicate(ctx context.Context, t bqsql.Table) (string, error) {
	db, err := s.projectDB(t.Project)
	if err != nil {
		return "", err
	}
	policies, err := rowPolicies(ctx, db, tableResource(t.Project, t.Dataset, t.Name)+"/rowAccessPolicies/")
	if err != nil {
		return "", err
	}
	filter, prohibited := policyPredicate(policies, func(member string) bool { return bqauth.MatchesGrantee(ctx, member) })
	if prohibited {
		return "", denied("Access Denied: Table " + t.Project + ":" + t.Dataset + "." + t.Name + ": User does not have permission to get filtered data.")
	}
	return filter, nil
}

func jsonReply(value any) (*reply, error) {
	body, err := json.Marshal(value)
	return &reply{status: http.StatusOK, header: http.Header{"Content-Type": {"application/json; charset=UTF-8"}}, body: body}, err
}

func listPage[T any](items []T, r *http.Request) ([]T, string, error) {
	query := r.URL.Query()
	start, size := 0, len(items)
	for key, dest := range map[string]*int{"pageToken": &start, "maxResults": &size} {
		if value := query.Get(key); value != "" {
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return nil, "", invalid("Invalid " + key)
			}
			*dest = n
		}
	}
	start = min(start, len(items))
	end := start + min(size, len(items)-start)
	next := ""
	if end > start && end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

func (h *handler) rowAccessPolicies(suffix string) (*reply, error) {
	ctx := h.r.Context()
	rt := h.rt
	table := tableResource(rt.project, rt.dataset, rt.table)
	exists, err := h.s.forward(ctx, h.em, http.MethodGet, "/bigquery/v2/"+table, "", "", nil)
	if err != nil || exists.status >= 300 {
		return exists, err
	}
	db, err := h.s.projectDB(rt.project)
	if err != nil {
		return nil, err
	}
	prefix := table + "/rowAccessPolicies/"
	id, verb, _ := strings.Cut(strings.TrimPrefix(suffix, "/"), ":")
	key := prefix + id
	if h.method == http.MethodGet && id == "" {
		policies, err := rowPolicies(ctx, db, prefix)
		if err != nil {
			return nil, err
		}
		for i := range policies {
			policies[i].Grantees = nil
		}
		page, next, err := listPage(policies, h.r)
		if err != nil {
			return nil, err
		}
		return jsonReply(bq.ListRowAccessPoliciesResponse{RowAccessPolicies: policyPointers(page), NextPageToken: next})
	}
	var policy bq.RowAccessPolicy
	if !(h.method == http.MethodPost && id == "") {
		var data []byte
		err := db.QueryRowContext(ctx, `SELECT policy FROM bigquery_row_policies WHERE resource=?`, key).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound("Not found: Row access policy %s", key)
		}
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &policy); err != nil {
			return nil, err
		}
	}
	switch {
	case verb == "getIamPolicy" && h.method == http.MethodPost:
		bindings := []bq.Binding{}
		if len(policy.Grantees) != 0 {
			bindings = append(bindings, bq.Binding{Role: "roles/bigquery.filteredDataViewer", Members: policy.Grantees})
		}
		return jsonReply(map[string]any{"version": 1, "etag": policy.Etag, "bindings": bindings})
	case verb == "" && h.method == http.MethodGet && id != "":
	case verb == "" && h.method == http.MethodDelete && id != "":
		_, err := db.ExecContext(ctx, `DELETE FROM bigquery_row_policies WHERE resource=?`, key)
		return &reply{status: http.StatusNoContent}, err
	case verb == "" && (h.method == http.MethodPost && id == "" || h.method == http.MethodPut && id != ""):
		var input bq.RowAccessPolicy
		if err := json.Unmarshal(h.body, &input); err != nil {
			return nil, invalid(err.Error())
		}
		if id == "" {
			id = ""
			if input.RowAccessPolicyReference != nil {
				id = input.RowAccessPolicyReference.PolicyId
			}
		}
		if !policyID.MatchString(id) || strings.TrimSpace(input.FilterPredicate) == "" {
			return nil, invalid("A valid policy ID and filterPredicate are required.")
		}
		// Ask GoogleSQL to validate the predicate against the target schema.
		query := "SELECT * FROM " + (bqsql.Table{Project: rt.project, Dataset: rt.dataset, Name: rt.table}).SQL() + " WHERE (" + input.FilterPredicate + "\n) LIMIT 0"
		if err := bqsql.ValidatePredicate(input.FilterPredicate); err != nil {
			return nil, invalid(err.Error())
		}

		body, _ := json.Marshal(map[string]any{"query": query, "useLegacySql": false})
		res, err := h.s.forward(ctx, h.em, http.MethodPost, "/bigquery/v2/projects/"+rt.project+"/queries", "", "", body)
		if err != nil || res.status >= 300 {
			return res, err
		}
		now := strconv.FormatInt(h.now(), 10)
		if h.method == http.MethodPost {
			policy.CreationTime = now
		}
		policy.RowAccessPolicyReference = &bq.RowAccessPolicyReference{ProjectId: rt.project, DatasetId: rt.dataset, TableId: rt.table, PolicyId: id}
		policy.FilterPredicate, policy.LastModifiedTime = input.FilterPredicate, now
		if input.Grantees != nil {
			policy.Grantees = input.Grantees
		}
		policy.Etag = ""
		data, _ := json.Marshal(policy)
		hash := sha256.Sum256(data)
		policy.Etag = base64.StdEncoding.EncodeToString(hash[:])
		data, _ = json.Marshal(policy)
		key = prefix + id
		if h.method == http.MethodPost {
			result, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO bigquery_row_policies VALUES (?,?)`, key, data)
			if err != nil {
				return nil, err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				return nil, &apiError{http.StatusConflict, "duplicate", "Already Exists: Row access policy " + key}
			}
		} else if _, err := db.ExecContext(ctx, `UPDATE bigquery_row_policies SET policy=? WHERE resource=?`, data, key); err != nil {
			return nil, err
		}
	default:
		return nil, notFound("Unknown row access policy method.")
	}
	policy.Grantees = nil
	return jsonReply(policy)
}

func policyPointers(items []bq.RowAccessPolicy) []*bq.RowAccessPolicy {
	out := make([]*bq.RowAccessPolicy, 0, len(items))
	for i := range items {
		out = append(out, &items[i])
	}
	return out
}

func (h *handler) listTableData() (*reply, error) {
	t := bqsql.Table{Project: h.rt.project, Dataset: h.rt.dataset, Name: h.rt.table}
	filter, err := h.s.rowPredicate(h.r.Context(), t)
	if err != nil {
		return nil, err
	}
	if filter != "" {
		return nil, denied("Use a GoogleSQL query or the Storage Read API to read a table with row access policies.")
	}
	return h.pass()
}

package bigquery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/bqauth"
	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func (s *Service) rewriteQueryReads(ctx context.Context, project string, body []byte, job bool) ([]byte, error) {
	var request map[string]any
	if json.Unmarshal(body, &request) != nil {
		return body, nil
	}
	config := request
	if job {
		jobConfig, _ := request["configuration"].(map[string]any)
		config, _ = jobConfig["query"].(map[string]any)
	}
	query, _ := config["query"].(string)
	if query == "" {
		return body, nil
	}
	dataset, _ := config["defaultDataset"].(map[string]any)
	defaultProject, _ := dataset["projectId"].(string)
	defaultDataset, _ := dataset["datasetId"].(string)
	legacy := config["useLegacySql"] == true
	original := query
	snapshots := map[bqsql.Table]string{}
	query, err := rewritePolicyReadsWithSource(query, project, defaultProject, defaultDataset, func(table bqsql.Table) (string, error) {
		if err := gcplocal.ValidateProjectID(table.Project); err != nil {
			return "", invalid(err.Error())
		}
		if err := bqauth.Authorize(ctx, "bigquery.tables.getData", tableResource(table.Project, table.Dataset, table.Name)); err != nil {
			return "", denied(err.Error())
		}
		filter, err := s.rowPredicate(ctx, table)
		if err != nil {
			return "", err
		}
		if table.Project == project {
			if filter != "" && legacy {
				return "", denied("Row access policies require GoogleSQL.")
			}
			return filteredSource(table, filter), nil
		}
		if legacy {
			return "", invalid("Cross-project queries require GoogleSQL.")
		}
		if snapshot, ok := snapshots[table]; ok {
			return snapshot, nil
		}
		snapshot, err := s.snapshotSQL(ctx, table, filter)
		snapshots[table] = snapshot
		return snapshot, err
	})
	if err != nil {
		return nil, err
	}

	if query == original {
		return body, nil
	}
	if len(query) > 1_000_000 {
		return nil, invalid("Expanded query exceeds the local 1 MB SQL limit.")
	}
	config["query"] = query
	return json.Marshal(request)
}

// snapshotSQL reads a remote source through its owning emulator and returns
// a typed, query-local relation. No copies remain in either project's database.
func (s *Service) snapshotSQL(ctx context.Context, table bqsql.Table, filter string) (string, error) {
	query := "SELECT * FROM " + table.SQL()
	if filter != "" {
		query += " WHERE " + filter
	}
	raw, err := s.QueryLogRows(ctx, table.Project, query)
	if err != nil {
		return "", invalid(err.Error())
	}
	type resultPage struct {
		Schema       struct{ Fields []column }
		Rows         []struct{ F []cell }
		PageToken    string
		JobReference struct{ JobID, Location string }
	}
	var page resultPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return "", err
	}
	cols := page.Schema.Fields
	if len(cols) == 0 {
		return "", invalid("Cross-project source returned no schema: " + table.SQL())
	}
	var out strings.Builder
	out.WriteString("(SELECT * FROM UNNEST(ARRAY<")
	out.WriteString(structType(cols))
	out.WriteString(">[")
	first := true
	for {
		for _, row := range page.Rows {
			if !first {
				out.WriteByte(',')
			}
			first = false
			out.WriteString("STRUCT(")
			for i, col := range cols {
				if i > 0 {
					out.WriteByte(',')
				}
				var v any
				if i < len(row.F) {
					v = decodeValue(col, row.F[i].V, repeated(col))
				}
				out.WriteString(columnLiteral(col, v))
			}
			out.WriteByte(')')
			if out.Len() > 1_000_000 {
				return "", invalid("Cross-project snapshot exceeds the local 1 MB SQL limit.")
			}
		}
		if page.PageToken == "" {
			break
		}
		em, err := s.emulatorFor(ctx, table.Project)
		if err != nil {
			return "", err
		}
		params := url.Values{"pageToken": {page.PageToken}, "location": {page.JobReference.Location}}
		path := "/bigquery/v2/projects/" + table.Project + "/queries/" + url.PathEscape(page.JobReference.JobID)
		em.writes.RLock()
		res, err := s.forward(ctx, em, http.MethodGet, path, params.Encode(), "", nil)
		em.writes.RUnlock()
		if err != nil {
			return "", err
		}
		if res.status >= 300 {
			return "", fmt.Errorf("reading snapshot page: HTTP %d: %s", res.status, res.body)
		}
		page.Rows, page.PageToken = nil, ""
		if err := json.Unmarshal(res.body, &page); err != nil {
			return "", err
		}
	}
	out.WriteString("]))")
	return out.String(), nil
}

func structType(cols []column) string {
	fields := make([]string, len(cols))
	for i, col := range cols {
		fields[i] = bqsql.Quote(col.Name) + " " + columnType(col)
	}
	return "STRUCT<" + strings.Join(fields, ",") + ">"
}

func columnType(col column) string {
	if repeated(col) {
		col.Mode = ""
		return "ARRAY<" + columnType(col) + ">"
	}
	switch normalType(col.Type) {
	case "RECORD":
		return structType(col.Fields)
	case "INTEGER":
		return "INT64"
	case "FLOAT":
		return "FLOAT64"
	case "BOOLEAN":
		return "BOOL"
	default:
		return strings.ToUpper(col.Type)
	}
}

func columnLiteral(col column, value any) string {
	typ := columnType(col)
	if repeated(col) {
		col.Mode = ""
		items, _ := value.([]any)
		literals := make([]string, len(items))
		for i, item := range items {
			literals[i] = columnLiteral(col, item)
		}
		return typ + "[" + strings.Join(literals, ",") + "]"
	}
	if value == nil {
		return "CAST(NULL AS " + typ + ")"
	}
	if normalType(col.Type) == "RECORD" {
		row, _ := value.(map[string]any)
		fields := make([]string, len(col.Fields))
		for i, child := range col.Fields {
			fields[i] = columnLiteral(child, row[child.Name])
		}
		return typ + "(" + strings.Join(fields, ",") + ")"
	}
	str := fmt.Sprint(value)
	switch typ {
	case "STRING":
		return sqlString(str)
	case "BYTES":
		return "FROM_BASE64(" + sqlString(str) + ")"
	case "JSON":
		return "PARSE_JSON(" + sqlString(str) + ")"
	case "GEOGRAPHY":
		return "ST_GEOGFROMTEXT(" + sqlString(str) + ")"
	case "TIMESTAMP":
		if seconds, err := strconv.ParseFloat(str, 64); err == nil {
			return fmt.Sprintf("TIMESTAMP_MICROS(%.0f)", seconds*1_000_000)
		}
	}
	return "CAST(" + sqlString(str) + " AS " + typ + ")"
}

package bigquery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const allLogsView = "_AllLogs"

// LinkedDataset is a read-only dataset backed by a Cloud Logging bucket.
type LinkedDataset struct {
	ID, Description, Location string
	Created                   time.Time
	Rows                      func() ([]LogRow, error)
}

type LogRow struct {
	Timestamp, ReceiveTimestamp                                    time.Time
	LogName, Severity, InsertID, ResourceType, Trace, SpanID       string
	TextPayload, JSONPayload, ProtoPayload, Labels, ResourceLabels any
}

// SetLinkedDatasets connects Cloud Logging before BigQuery starts serving.
func (s *Service) SetLinkedDatasets(list func(project string) ([]LinkedDataset, error)) {
	s.linkedDatasets = list
}

// LockDatasetNames serializes dataset creation with Cloud Logging link creation.
func (s *Service) LockDatasetNames() func() {
	s.datasetNames.Lock()
	return s.datasetNames.Unlock
}

// HasDataset reports whether BigQuery already owns a dataset name.
func (s *Service) HasDataset(project, dataset string) (bool, error) {
	db, err := s.projectDB(project)
	if err != nil {
		return false, err
	}
	var exists bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM bigquery_datasets WHERE dataset = ?)`, dataset).Scan(&exists)
	return exists, err
}

func (d LinkedDataset) resource(project, base string) map[string]any {
	ds := map[string]any{
		"datasetReference": map[string]string{"projectId": project, "datasetId": d.ID},
		"description":      d.Description, "location": d.Location, "type": "LINKED",
	}
	fillDataset(ds, project, d.ID, datasetMeta{Access: json.RawMessage("[]"), Created: d.Created.UnixMilli(), Modified: d.Created.UnixMilli()}, base)
	return ds
}

func (d LinkedDataset) table(project, base string) map[string]any {
	return map[string]any{
		"kind": "bigquery#table", "type": "VIEW", "id": project + ":" + d.ID + "." + allLogsView,
		"selfLink":       base + "/bigquery/v2/projects/" + project + "/datasets/" + d.ID + "/tables/" + allLogsView,
		"tableReference": map[string]string{"projectId": project, "datasetId": d.ID, "tableId": allLogsView},
		"schema":         map[string]any{"fields": logColumns},
	}
}

func linkedResponse(w http.ResponseWriter, r *http.Request, rt route, base string, ds LinkedDataset) {
	if r.Method != http.MethodGet {
		writeError(w, &apiError{http.StatusForbidden, "accessDenied", "Linked datasets are read-only."})
		return
	}
	switch {
	case rt.kind == kindDataset:
		writeJSON(w, http.StatusOK, ds.resource(rt.project, base))
	case rt.kind == kindTables:
		writeJSON(w, http.StatusOK, map[string]any{"kind": "bigquery#tableList", "tables": []any{ds.table(rt.project, base)}, "totalItems": 1})
	case rt.kind == kindTable && rt.table == allLogsView:
		writeJSON(w, http.StatusOK, ds.table(rt.project, base))
	default:
		writeError(w, notFound("Linked dataset %s only exposes the _AllLogs view through SQL.", ds.ID))
	}
}

var logColumns = []column{
	{Name: "timestamp", Type: "TIMESTAMP"}, {Name: "receive_timestamp", Type: "TIMESTAMP"},
	{Name: "log_name", Type: "STRING"}, {Name: "severity", Type: "STRING"}, {Name: "insert_id", Type: "STRING"},
	{Name: "resource", Type: "RECORD", Fields: []column{{Name: "type", Type: "STRING"}, {Name: "labels", Type: "JSON"}}},
	{Name: "trace", Type: "STRING"}, {Name: "span_id", Type: "STRING"}, {Name: "text_payload", Type: "STRING"},
	{Name: "json_payload", Type: "JSON"}, {Name: "proto_payload", Type: "JSON"}, {Name: "labels", Type: "JSON"},
}

// LogRowsSQL represents a snapshot as a typed SELECT. Using literals keeps
// Logging authoritative for retention and avoids leaving copied logs in BigQuery.
func LogRowsSQL(rows []LogRow) (string, error) {
	var out strings.Builder
	out.WriteString("(SELECT CAST(NULL AS TIMESTAMP) AS timestamp, CAST(NULL AS TIMESTAMP) AS receive_timestamp, " +
		"CAST(NULL AS STRING) AS log_name, CAST(NULL AS STRING) AS severity, CAST(NULL AS STRING) AS insert_id, " +
		"CAST(NULL AS STRUCT<type STRING, labels JSON>) AS resource, CAST(NULL AS STRING) AS trace, " +
		"CAST(NULL AS STRING) AS span_id, CAST(NULL AS STRING) AS text_payload, " +
		"CAST(NULL AS JSON) AS json_payload, CAST(NULL AS JSON) AS proto_payload, CAST(NULL AS JSON) AS labels FROM UNNEST([1]) WHERE FALSE")
	for _, row := range rows {
		fmt.Fprintf(&out, " UNION ALL SELECT %s,%s,%s,%s,%s,STRUCT(%s AS type,%s AS labels),%s,%s,%s,%s,%s,%s",
			timestampSQL(row.Timestamp), timestampSQL(row.ReceiveTimestamp), sqlString(row.LogName), sqlString(row.Severity),
			sqlString(row.InsertID), sqlString(row.ResourceType), jsonSQL(row.ResourceLabels), sqlString(row.Trace),
			sqlString(row.SpanID), sqlString(row.TextPayload), jsonSQL(row.JSONPayload), jsonSQL(row.ProtoPayload), jsonSQL(row.Labels))
		if out.Len() > 1_000_000 {
			return "", fmt.Errorf("log snapshot exceeds the local 1 MB SQL limit")
		}
	}
	out.WriteByte(')')
	return out.String(), nil
}

func timestampSQL(t time.Time) string {
	if t.IsZero() {
		return "CAST(NULL AS TIMESTAMP)"
	}
	return "TIMESTAMP " + sqlString(t.UTC().Format(time.RFC3339Nano))
}

func sqlString(v any) string {
	if v == nil {
		return "CAST(NULL AS STRING)"
	}
	data, _ := json.Marshal(v)
	// JSON double-quoted strings are also GoogleSQL string literals.
	return string(data)
}

func jsonSQL(v any) string {
	data, _ := json.Marshal(v)
	if string(data) == "null" {
		return "CAST(NULL AS JSON)"
	}
	return "PARSE_JSON(" + sqlString(string(data)) + ")"
}

func rewriteLinkedQuery(project string, body []byte, job bool, datasets []LinkedDataset) ([]byte, error) {
	if len(datasets) == 0 {
		return body, nil
	}
	var req map[string]any
	if json.Unmarshal(body, &req) != nil {
		return body, nil
	}
	config := req
	if job {
		c, _ := req["configuration"].(map[string]any)
		config, _ = c["query"].(map[string]any)
	}
	query, _ := config["query"].(string)
	if query == "" {
		return body, nil
	}
	rewritten, err := RewriteSQLIdentifiers(query, false, func(name string) (string, error) {
		parts := strings.Split(name, ".")
		if len(parts) != 3 || parts[0] != project || parts[2] != allLogsView {
			return "", nil
		}
		index := slices.IndexFunc(datasets, func(ds LinkedDataset) bool { return ds.ID == parts[1] })
		if index < 0 {
			return "", nil
		}
		if config["useLegacySql"] == true {
			return "", fmt.Errorf("linked datasets require GoogleSQL")
		}
		rows, err := datasets[index].Rows()
		if err != nil {
			return "", err
		}
		return LogRowsSQL(rows)
	})
	if err != nil || rewritten == query {
		return body, err
	}
	if len(rewritten) > 1_000_000 {
		return nil, fmt.Errorf("expanded query exceeds the local 1 MB SQL limit")
	}
	config["query"] = rewritten
	return json.Marshal(req)
}

// RewriteSQLIdentifiers rewrites complete backtick-quoted identifiers,
// preserving SQL string literals and comments.
func RewriteSQLIdentifiers(query string, singleStatement bool, replace func(string) (string, error)) (string, error) {
	var out strings.Builder
	for i := 0; i < len(query); {
		start := i
		c := query[i]
		i++
		switch {
		case singleStatement && c == ';':
			return "", fmt.Errorf("only one SQL statement is supported")
		case c == '\'' || c == '"' || c == '`':
			delim := string(c)
			if c != '`' && strings.HasPrefix(query[i:], delim+delim) {
				delim += delim + delim
				i += 2
			}
			for i < len(query) && !strings.HasPrefix(query[i:], delim) {
				if query[i] == '\\' && i+1 < len(query) {
					i++
				}
				i++
			}
			if i < len(query) {
				end := i
				i += len(delim)
				if c == '`' {
					sql, err := replace(query[start+1 : end])
					if err != nil {
						return "", err
					}
					if sql != "" {
						out.WriteString(sql)
						continue
					}
				}
			}
		case c == '#' || strings.HasPrefix(query[start:], "--"):
			if n := strings.IndexByte(query[i:], '\n'); n >= 0 {
				i += n
			} else {
				i = len(query)
			}
		case strings.HasPrefix(query[start:], "/*"):
			if n := strings.Index(query[i+1:], "*/"); n >= 0 {
				i += n + 3
			} else {
				i = len(query)
			}
		}
		out.WriteString(query[start:i])
	}
	return out.String(), nil
}

// QueryLogRows runs a GoogleSQL statement in the same backend as jobs.query.
func (s *Service) QueryLogRows(ctx context.Context, project, query string) ([]byte, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, err
	}
	em, err := s.emulatorFor(ctx, project)
	if err != nil {
		return nil, err
	}
	em.writes.Lock()
	defer em.writes.Unlock()
	body, err := json.Marshal(map[string]any{"query": query, "useLegacySql": false})
	if err != nil {
		return nil, err
	}
	res, err := s.forward(ctx, em, http.MethodPost, "/bigquery/v2/projects/"+project+"/queries", "", "application/json", body)
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("BigQuery returned HTTP %d: %s", res.status, bytes.TrimSpace(res.body))
	}
	return res.body, nil
}

func (s *Service) linked(project string) ([]LinkedDataset, error) {
	if s.linkedDatasets == nil {
		return nil, nil
	}
	return s.linkedDatasets(project)
}

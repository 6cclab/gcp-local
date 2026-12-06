package bigquery

// Rows from Cloud Logging's sinks. Each log's entries go to a table of its
// own, whose schema grows with the fields entries bring, as Cloud Logging's
// export does. The emulator can't add a column: it answers a schema patch,
// and ALTER TABLE, without making the change. So a table that needs a new
// column is made again, with its rows.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// column is a schema's field.
type column struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Mode   string   `json:"mode,omitempty"`
	Fields []column `json:"fields,omitempty"`
}

// cleanValue drops what has no column: nulls, empty objects and lists, and
// nulls in lists. ok is false when nothing is left.
func cleanValue(v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if c, ok := cleanValue(e); ok {
				out[k] = c
			}
		}
		return out, len(out) > 0
	case []any:
		var out []any
		for _, e := range x {
			if c, ok := cleanValue(e); ok {
				out = append(out, c)
			}
		}
		return out, len(out) > 0
	}
	return v, true
}

// inferColumn is a value's column: strings are STRING (TIMESTAMP when
// asTime), numbers FLOAT, booleans BOOLEAN, objects RECORD, lists REPEATED
// of their elements' type. ok is false for a list of lists, or of mixed
// types, which BigQuery has no column for.
func inferColumn(name string, v any, asTime bool) (column, bool) {
	switch x := v.(type) {
	case string:
		if asTime {
			return column{Name: name, Type: "TIMESTAMP"}, true
		}
		return column{Name: name, Type: "STRING"}, true
	case float64, int, int64:
		return column{Name: name, Type: "FLOAT"}, true
	case bool:
		return column{Name: name, Type: "BOOLEAN"}, true
	case map[string]any:
		c := column{Name: name, Type: "RECORD"}
		for _, k := range sortedKeys(x) {
			f, ok := inferColumn(k, x[k], false)
			if !ok {
				return column{}, false
			}
			c.Fields = append(c.Fields, f)
		}
		return c, true
	case []any:
		var elem column
		for i, e := range x {
			if _, nested := e.([]any); nested {
				return column{}, false
			}
			c, ok := inferColumn(name, e, asTime)
			if !ok {
				return column{}, false
			}
			if i == 0 {
				elem = c
				continue
			}
			merged, _, err := mergeColumns([]column{elem}, []column{c})
			if err != nil {
				return column{}, false
			}
			elem = merged[0]
		}
		elem.Mode = "REPEATED"
		return elem, true
	}
	return column{}, false
}

// normalType is a type's legacy name, which the emulator and BigQuery mix.
func normalType(t string) string {
	switch strings.ToUpper(t) {
	case "FLOAT64":
		return "FLOAT"
	case "INT64":
		return "INTEGER"
	case "BOOL":
		return "BOOLEAN"
	case "STRUCT":
		return "RECORD"
	}
	return strings.ToUpper(t)
}

func repeated(c column) bool { return strings.EqualFold(c.Mode, "REPEATED") }

// mergeColumns adds to a schema the columns it lacks, matching names
// whatever their case, as BigQuery does. changed reports whether it grew;
// an error is a column whose type or mode differs.
func mergeColumns(have, add []column) (out []column, changed bool, err error) {
	out = append([]column(nil), have...)
	for _, a := range add {
		i := -1
		for j, h := range out {
			if strings.EqualFold(h.Name, a.Name) {
				i = j
				break
			}
		}
		if i < 0 {
			out = append(out, a)
			changed = true
			continue
		}
		h := out[i]
		if normalType(h.Type) != normalType(a.Type) || repeated(h) != repeated(a) {
			return nil, false, fmt.Errorf("%s is %s in the table, and %s in the row", h.Name, describeColumn(h), describeColumn(a))
		}
		if normalType(h.Type) == "RECORD" {
			fields, grew, err := mergeColumns(h.Fields, a.Fields)
			if err != nil {
				return nil, false, fmt.Errorf("%s.%v", h.Name, err)
			}
			if grew {
				h.Fields = fields
				out[i] = h
				changed = true
			}
		}
	}
	return out, changed, nil
}

func describeColumn(c column) string {
	if repeated(c) {
		return "a list of " + normalType(c.Type)
	}
	return normalType(c.Type)
}

// cell is a value as tabledata.list answers it.
type cell struct {
	V any `json:"v"`
}

// decodeRow turns a row from tabledata.list back into the JSON insertAll
// takes: records as objects, repeated fields as lists, and other values as
// the strings they came as (insertAll reads them back the same).
func decodeRow(cols []column, f []cell) map[string]any {
	out := map[string]any{}
	for i, c := range cols {
		if i >= len(f) {
			break
		}
		if v := decodeValue(c, f[i].V, repeated(c)); v != nil {
			out[c.Name] = v
		}
	}
	return out
}

func decodeValue(c column, v any, list bool) any {
	if v == nil {
		return nil
	}
	if list {
		items, _ := v.([]any)
		var out []any
		for _, it := range items {
			m, _ := it.(map[string]any)
			if d := decodeValue(c, m["v"], false); d != nil {
				out = append(out, d)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	if normalType(c.Type) == "RECORD" {
		m, _ := v.(map[string]any)
		raw, _ := json.Marshal(m["f"])
		var f []cell
		json.Unmarshal(raw, &f)
		return decodeRow(c.Fields, f)
	}
	return v
}

// AppendRows adds rows to a table of a dataset ("projects/P/datasets/D"),
// creating the table, or making it again with more columns, to fit them.
// Top-level strings named in timeColumns are TIMESTAMPs; a new table is
// partitioned by day on the first of them when partitioned is set. Rows
// whose values don't fit the table's columns are left out, and counted in
// skipped, as Cloud Logging leaves out entries that don't match.
func (s *Service) AppendRows(ctx context.Context, dataset, table string, partitioned bool, timeColumns []string, rows []map[string]any) (skipped int, err error) {
	parts := strings.Split(dataset, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "datasets" {
		return 0, fmt.Errorf("%q isn't a dataset: use projects/P/datasets/D", dataset)
	}
	project, datasetID := parts[1], parts[3]
	links, err := s.linked(project)
	if err != nil {
		return 0, err
	}
	for _, link := range links {
		if link.ID == datasetID {
			return 0, fmt.Errorf("linked datasets are read-only")
		}
	}
	em, err := s.emulatorFor(ctx, project)
	if err != nil {
		return 0, err
	}
	em.writes.Lock()
	defer em.writes.Unlock()

	tables := "/bigquery/v2/projects/" + project + "/datasets/" + datasetID + "/tables"
	path := tables + "/" + url.PathEscape(table)
	call := func(method, p, query string, body any) (*reply, error) {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		res, err := s.forward(ctx, em, method, p, query, "", b)
		if err == nil && res.status >= 300 && !(method == http.MethodGet && res.status == http.StatusNotFound) {
			err = fmt.Errorf("%s %s: %d %s", method, p, res.status, strings.TrimSpace(string(res.body)))
		}
		return res, err
	}

	var current struct {
		Schema           struct{ Fields []column } `json:"schema"`
		TimePartitioning json.RawMessage           `json:"timePartitioning"`
	}
	res, err := call(http.MethodGet, path, "", nil)
	if err != nil {
		return 0, err
	}
	exists := res.status == http.StatusOK
	if exists {
		json.Unmarshal(res.body, &current)
	}

	asTime := map[string]bool{}
	for _, c := range timeColumns {
		asTime[c] = true
	}
	schema := current.Schema.Fields
	grew := false
	var fit []map[string]any
	for _, row := range rows {
		cleaned, ok := cleanValue(row)
		if !ok {
			skipped++
			continue
		}
		r := cleaned.(map[string]any)
		var cols []column
		bad := false
		for _, k := range sortedKeys(r) {
			c, ok := inferColumn(k, r[k], asTime[k])
			if !ok {
				bad = true
				break
			}
			cols = append(cols, c)
		}
		merged, changed, err := mergeColumns(schema, cols)
		if bad || err != nil {
			skipped++
			continue
		}
		schema, grew = merged, grew || changed
		fit = append(fit, r)
	}
	if len(fit) == 0 {
		return skipped, nil
	}

	var keep []map[string]any // a table made again keeps its rows
	if exists && grew {
		token := ""
		for {
			q := url.Values{"maxResults": {"10000"}}
			if token != "" {
				q.Set("pageToken", token)
			}
			res, err := call(http.MethodGet, path+"/data", q.Encode(), nil)
			if err != nil {
				return skipped, err
			}
			var page struct {
				Rows      []struct{ F []cell } `json:"rows"`
				PageToken string               `json:"pageToken"`
			}
			if err := json.Unmarshal(res.body, &page); err != nil {
				return skipped, err
			}
			for _, r := range page.Rows {
				keep = append(keep, decodeRow(current.Schema.Fields, r.F))
			}
			if page.PageToken == "" || len(page.Rows) == 0 {
				break
			}
			token = page.PageToken
		}
		if _, err := call(http.MethodDelete, path, "", nil); err != nil {
			return skipped, err
		}
	}
	if !exists || grew {
		def := map[string]any{
			"tableReference": map[string]string{"projectId": project, "datasetId": datasetID, "tableId": table},
			"schema":         map[string]any{"fields": schema},
		}
		if len(current.TimePartitioning) > 0 {
			def["timePartitioning"] = current.TimePartitioning
		} else if !exists && partitioned && len(timeColumns) > 0 {
			def["timePartitioning"] = map[string]string{"type": "DAY", "field": timeColumns[0]}
		}
		if _, err := call(http.MethodPost, tables, "", def); err != nil {
			return skipped, err
		}
	}

	insert := func(rows []map[string]any) error {
		for len(rows) > 0 {
			n := min(len(rows), 500)
			var body struct {
				Rows []map[string]any `json:"rows"`
			}
			for _, r := range rows[:n] {
				body.Rows = append(body.Rows, map[string]any{"json": r})
			}
			b, _ := json.Marshal(body)
			var fields []field
			raw, _ := json.Marshal(schema)
			json.Unmarshal(raw, &fields)
			res, err := s.forward(ctx, em, http.MethodPost, path+"/insertAll", "", "", rowsInSchemaCase(b, fields))
			if err != nil {
				return err
			}
			var out struct {
				InsertErrors []json.RawMessage `json:"insertErrors"`
			}
			json.Unmarshal(res.body, &out)
			if res.status >= 300 || len(out.InsertErrors) > 0 {
				return fmt.Errorf("insertAll %s: %d %s", path, res.status, strings.TrimSpace(string(res.body)))
			}
			rows = rows[n:]
		}
		return nil
	}
	if err := insert(keep); err != nil {
		return skipped, fmt.Errorf("%s was made again with more columns, and its rows couldn't be put back: %v", table, err)
	}
	return skipped, insert(fit)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

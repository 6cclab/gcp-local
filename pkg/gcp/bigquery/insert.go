package bigquery

// Rows into a table that already exists, for Pub/Sub's BigQuery
// subscriptions. Unlike AppendRows, nothing is created or widened: a missing
// table, or a row the table can't take, is an error.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ErrTableNotFound is returned when the dataset or the table doesn't exist.
var ErrTableNotFound = errors.New("table not found")

// ErrRowsRejected wraps the error of an insert the table refused.
var ErrRowsRejected = errors.New("the table refused the rows")

// Column is a field of a table's schema.
type Column struct {
	Name   string
	Type   string // STRING, BYTES, INTEGER, FLOAT, BOOLEAN, TIMESTAMP, RECORD, JSON...
	Mode   string // NULLABLE, REQUIRED or REPEATED
	Fields []Column
}

func exported(cols []column) []Column {
	var out []Column
	for _, c := range cols {
		out = append(out, Column{c.Name, normalType(c.Type), strings.ToUpper(c.Mode), exported(c.Fields)})
	}
	return out
}

func tablePath(table string) (project, path string, err error) {
	parts := strings.Split(table, ".")
	if len(parts) != 3 {
		return "", "", fmt.Errorf("%q isn't a table: use project.dataset.table", table)
	}
	return parts[0], "/bigquery/v2/projects/" + parts[0] + "/datasets/" + parts[1] + "/tables/" + url.PathEscape(parts[2]), nil
}

// schemaOf reads a table's schema from the emulator.
func (s *Service) schemaOf(ctx context.Context, em *emulator, path string) ([]column, error) {
	res, err := s.forward(ctx, em, http.MethodGet, path, "", "", nil)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusNotFound {
		return nil, ErrTableNotFound
	}
	if res.status >= 300 {
		return nil, fmt.Errorf("GET %s: %d %s", path, res.status, strings.TrimSpace(string(res.body)))
	}
	var t struct {
		Schema struct{ Fields []column } `json:"schema"`
	}
	if err := json.Unmarshal(res.body, &t); err != nil {
		return nil, err
	}
	return t.Schema.Fields, nil
}

// TableColumns returns the columns of a table ("project.dataset.table").
func (s *Service) TableColumns(ctx context.Context, table string) ([]Column, error) {
	project, path, err := tablePath(table)
	if err != nil {
		return nil, err
	}
	em, err := s.emulatorFor(ctx, project)
	if err != nil {
		return nil, err
	}
	cols, err := s.schemaOf(ctx, em, path)
	return exported(cols), err
}

// InsertRows adds rows to an existing table ("project.dataset.table"). Every
// row goes in, or an error says why not.
func (s *Service) InsertRows(ctx context.Context, table string, rows []map[string]any) error {
	return s.insertRows(ctx, table, rows, 500)
}

func (s *Service) insertRows(ctx context.Context, table string, rows []map[string]any, batchSize int) error {
	project, path, err := tablePath(table)
	if err != nil {
		return err
	}
	em, err := s.emulatorFor(ctx, project)
	if err != nil {
		return err
	}
	em.writes.Lock()
	defer em.writes.Unlock()
	cols, err := s.schemaOf(ctx, em, path)
	if err != nil {
		return err
	}
	var fields []field
	raw, _ := json.Marshal(cols)
	json.Unmarshal(raw, &fields)
	for len(rows) > 0 {
		n := min(len(rows), batchSize)
		var body struct {
			Rows []map[string]any `json:"rows"`
		}
		for _, r := range rows[:n] {
			body.Rows = append(body.Rows, map[string]any{"json": r})
		}
		b, _ := json.Marshal(body)
		res, err := s.forward(ctx, em, http.MethodPost, path+"/insertAll", "", "", rowsInSchemaCase(b, fields))
		if err != nil {
			return err
		}
		var out struct {
			InsertErrors []json.RawMessage `json:"insertErrors"`
		}
		json.Unmarshal(res.body, &out)
		if res.status >= 300 || len(out.InsertErrors) > 0 {
			return fmt.Errorf("%w: insertAll %s: %d %s", ErrRowsRejected, path, res.status, strings.TrimSpace(string(res.body)))
		}
		rows = rows[n:]
	}
	return nil
}

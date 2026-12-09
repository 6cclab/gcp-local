package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	bq "google.golang.org/api/bigquery/v2"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// ExportRow includes a stable streaming insert ID for retries.
type ExportRow struct {
	ID   string
	Data map[string]any
}

// ExportSchema is the subset of the standard usage cost schema written locally.
func ExportSchema() *bq.TableSchema {
	field := func(name, kind string) *bq.TableFieldSchema { return &bq.TableFieldSchema{Name: name, Type: kind} }
	record := func(name, mode string, fields ...*bq.TableFieldSchema) *bq.TableFieldSchema {
		return &bq.TableFieldSchema{Name: name, Type: "RECORD", Mode: mode, Fields: fields}
	}
	return &bq.TableSchema{Fields: []*bq.TableFieldSchema{
		field("billing_account_id", "STRING"),
		record("service", "", field("id", "STRING"), field("description", "STRING")),
		record("sku", "", field("id", "STRING"), field("description", "STRING")),
		record("project", "", field("id", "STRING"), field("number", "STRING")),
		record("usage", "", field("amount", "FLOAT"), field("unit", "STRING"), field("amount_in_pricing_units", "FLOAT"), field("pricing_unit", "STRING")),
		record("labels", "REPEATED", field("key", "STRING"), field("value", "STRING")),
		record("credits", "REPEATED", field("type", "STRING"), field("amount", "FLOAT")),
		record("invoice", "", field("month", "STRING")),
		field("cost", "FLOAT"), field("cost_type", "STRING"), field("currency", "STRING"),
		field("currency_conversion_rate", "FLOAT"),
		field("usage_start_time", "TIMESTAMP"), field("usage_end_time", "TIMESTAMP"), field("export_time", "TIMESTAMP"),
	}}
}

// ValidateExportDataset checks the local billing export destination.
func ValidateExportDataset(dataset string) error {
	parts := strings.Split(dataset, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "datasets" || gcplocal.ValidateProjectID(parts[1]) != nil ||
		parts[3] == "" || len(parts[3]) > 1024 || strings.ContainsFunc(parts[3], func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_')
	}) {
		return fmt.Errorf("invalid billing export dataset %q, use projects/PROJECT/datasets/DATASET", dataset)
	}
	return nil
}

func exportData(u Usage, now time.Time) map[string]any {
	sku := prices[u.SKU]
	if sku.description == "" {
		sku.description = u.SKU
	}
	ts := func(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }
	labels := make([]map[string]any, 0, len(u.Labels))
	for _, key := range slices.Sorted(maps.Keys(u.Labels)) {
		labels = append(labels, map[string]any{"key": key, "value": u.Labels[key]})
	}
	credits := make([]map[string]any, 0, len(u.Credits))
	for _, kind := range slices.Sorted(maps.Keys(u.Credits)) {
		credits = append(credits, map[string]any{"type": kind, "amount": u.Credits[kind]})
	}
	return map[string]any{
		"billing_account_id": accountID(u.Account),
		"service":            map[string]any{"id": u.Service, "description": serviceDescription(u.Service)},
		"sku":                map[string]any{"id": u.SKU, "description": sku.description},
		"project":            map[string]any{"id": u.Project, "number": gcplocal.ProjectNumber(u.Project)},
		"usage":              map[string]any{"amount": u.Amount, "unit": sku.unit, "amount_in_pricing_units": u.Amount, "pricing_unit": sku.unit},
		"labels":             labels, "credits": credits,
		"invoice": map[string]any{"month": u.Start.In(pacific).Format("200601")},
		"cost":    u.Cost, "cost_type": "regular", "currency": currency, "currency_conversion_rate": 1,
		"usage_start_time": ts(u.Start), "usage_end_time": ts(u.End), "export_time": ts(now),
	}
}

func (s *Service) export(ctx context.Context, now time.Time) error {
	dataset := s.options.Dataset
	var last int64
	err := s.db.QueryRowContext(ctx, `SELECT last_id FROM billing_exports WHERE dataset = ?`, dataset).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, record FROM billing_usage WHERE id > ? ORDER BY id LIMIT 500`, last)
	if err != nil {
		return err
	}
	type entry struct {
		id    int64
		table string
		row   ExportRow
	}
	var entries []entry
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		u, err := readUsage(raw)
		if err != nil {
			rows.Close()
			return err
		}
		table := "gcp_billing_export_v1_" + strings.ReplaceAll(accountID(u.Account), "-", "_")
		entries = append(entries, entry{id, table, ExportRow{strconv.FormatInt(id, 10), exportData(u, now)}})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for len(entries) > 0 {
		table := entries[0].table
		var batch []ExportRow
		for len(entries) > 0 && entries[0].table == table {
			item := entries[0]
			last = item.id
			batch = append(batch, item.row)
			entries = entries[1:]
		}
		if err := s.options.Export(ctx, dataset, table, batch); err != nil {
			return fmt.Errorf("export billing usage to %s/%s: %w", dataset, table, err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO billing_exports(dataset, last_id) VALUES (?, ?)
			ON CONFLICT(dataset) DO UPDATE SET last_id = excluded.last_id`, dataset, last); err != nil {
			return err
		}
	}
	return nil
}

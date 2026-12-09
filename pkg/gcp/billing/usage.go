package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const usageSchema = `
ALTER TABLE billing_projects ADD COLUMN linked_ns INTEGER NOT NULL DEFAULT 0;
CREATE TABLE billing_usage (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	account TEXT NOT NULL,
	project TEXT NOT NULL,
	service TEXT NOT NULL,
	start_ns INTEGER NOT NULL,
	end_ns INTEGER NOT NULL,
	record TEXT NOT NULL
);
CREATE INDEX billing_usage_account_period ON billing_usage(account, end_ns);
CREATE TABLE billing_notifications (budget TEXT PRIMARY KEY, slot INTEGER NOT NULL);
CREATE TABLE billing_exports (dataset TEXT PRIMARY KEY, last_id INTEGER NOT NULL);
`

type Usage = meter.Usage

type UsageSource = meter.UsageSource

func (s *Service) saveUsage(ctx context.Context, tx *sql.Tx, u Usage) error {
	if s.options.Ancestors != nil {
		u.Ancestors = s.options.Ancestors("projects/" + u.Project)
	}
	data, err := json.Marshal(struct {
		Usage
		Ancestors []string `json:"ancestors,omitempty"`
	}{u, u.Ancestors})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_usage(account, project, service, start_ns, end_ns, record)
		VALUES (?, ?, ?, ?, ?, ?)`, u.Account, u.Project, u.Service, u.Start.UnixNano(), u.End.UnixNano(), data)
	return err
}

func readUsage(raw []byte) (Usage, error) {
	var row struct {
		Usage
		Ancestors []string `json:"ancestors"`
	}
	err := json.Unmarshal(raw, &row)
	row.Usage.Ancestors = row.Ancestors
	return row.Usage, err
}

func (s *Service) collect(ctx context.Context, now time.Time) error {
	if !now.After(s.sampled) {
		return nil
	}
	if len(s.options.Sources) == 0 {
		s.sampled = now
		return nil
	}
	links, err := s.db.QueryContext(ctx, `SELECT project, account, linked_ns FROM billing_projects ORDER BY project`)
	if err != nil {
		return err
	}
	type link struct {
		project, account string
		since            int64
	}
	var projects []link
	for links.Next() {
		var l link
		if err := links.Scan(&l.project, &l.account, &l.since); err != nil {
			links.Close()
			return err
		}
		projects = append(projects, l)
	}
	links.Close()
	if err := links.Err(); err != nil {
		return err
	}
	var batch []Usage
	for _, l := range projects {
		start := s.sampled
		if l.since != 0 {
			if linked := time.Unix(0, l.since); linked.After(start) {
				start = linked
			}
		}
		if !now.After(start) {
			continue
		}
		for _, source := range s.options.Sources {
			rows, err := source.BillingUsage(l.project, start, now)
			if err != nil {
				return fmt.Errorf("measure usage for %s: %w", l.project, err)
			}
			for _, row := range rows {
				price, ok := prices[row.SKU]
				if !ok {
					return fmt.Errorf("no price for SKU %q", row.SKU)
				}
				row.Project, row.Account = l.project, l.account
				row.Cost = row.Amount * price.usd
				if row.Amount > 0 {
					batch = append(batch, row)
				}
			}
		}
	}
	if len(batch) != 0 {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, row := range batch {
			if err := s.saveUsage(ctx, tx, row); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	s.sampled = now
	return nil
}

// LocalHandler serves the emulator's usage injection and spend report routes.
func (s *Service) LocalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /billing/usage", s.injectUsage)
	mux.HandleFunc("GET /billing/spend", s.reportSpend)
	return mux
}

func (s *Service) injectUsage(w http.ResponseWriter, r *http.Request) {
	var u Usage
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(&u); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		http.Error(w, "Expected a billing usage JSON object.", http.StatusBadRequest)
		return
	}
	var ok bool
	u.Project, ok = gcplocal.ResolveProject(s.stateDir, strings.TrimPrefix(u.Project, "projects/"))
	if !ok || u.Service == "" || u.SKU == "" || !finiteNonnegative(u.Amount) || !finiteNonnegative(u.Cost) {
		http.Error(w, "Specify a project, service, SKU and nonnegative usage and cost.", http.StatusBadRequest)
		return
	}
	u.Service = strings.TrimPrefix(u.Service, "services/")
	if _, sku, ok := strings.Cut(u.SKU, "/skus/"); ok {
		u.SKU = sku
	}
	for kind, amount := range u.Credits {
		if kind == "" || amount > 0 || math.IsInf(amount, 0) || math.IsNaN(amount) {
			http.Error(w, "Credit amounts must be nonpositive.", http.StatusBadRequest)
			return
		}
	}
	if u.Start.IsZero() {
		u.Start = s.options.Now().UTC()
	}
	if u.End.IsZero() {
		u.End = u.Start
	}
	if u.End.Before(u.Start) || !validUsageTime(u.Start) || !validUsageTime(u.End) {
		http.Error(w, "Invalid usage interval.", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	if u.Account == "" {
		err = tx.QueryRowContext(ctx, `SELECT account FROM billing_projects WHERE project = ?`, u.Project).Scan(&u.Account)
		if errors.Is(err, sql.ErrNoRows) {
			u.Account, err = DefaultAccount, nil
		}
	} else {
		u.Account = "billingAccounts/" + strings.TrimPrefix(u.Account, "billingAccounts/")
		if _, err := readAccount(tx, u.Account); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if err == nil {
		err = s.saveUsage(ctx, tx, u)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validUsageTime(t time.Time) bool { return time.Unix(0, t.UnixNano()).Equal(t) }

func finiteNonnegative(v float64) bool { return v >= 0 && !math.IsInf(v, 0) }

func (s *Service) reportSpend(w http.ResponseWriter, r *http.Request) {
	now := s.options.Now().UnixNano()
	rows, err := s.db.QueryContext(r.Context(), `SELECT project, service, SUM(json_extract(record, '$.cost')
		* CASE WHEN end_ns > ? THEN (?-start_ns)*1.0/(end_ns-start_ns) ELSE 1 END)
		FROM billing_usage WHERE start_ns <= ? GROUP BY project, service ORDER BY project, service`,
		now, now, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type total struct {
		Project     string  `json:"project"`
		Service     string  `json:"service"`
		ServiceName string  `json:"serviceName"`
		Cost        float64 `json:"cost"`
	}
	totals := make([]total, 0)
	for rows.Next() {
		var item total
		if err := rows.Scan(&item.Project, &item.Service, &item.Cost); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		item.ServiceName = serviceDescription(item.Service)
		totals = append(totals, item)
	}
	if err := rows.Err(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(totals)
}

package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const NotificationInterval = 6 * time.Hour
const PublisherMember = "serviceAccount:billing-budget-alert@system.gserviceaccount.com"

type Options struct {
	Now       func() time.Time
	Sources   []UsageSource
	Ancestors func(resource string) []string
	Publish   func(ctx context.Context, topic string, data []byte, attributes map[string]string) error
	Export    func(ctx context.Context, dataset, table string, rows []ExportRow) error
	Dataset   string
}

// Tick records estimates and processes pending deliveries on the service clock.
func (s *Service) Tick(ctx context.Context) error {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	now := s.options.Now().UTC()
	collectErr := s.collect(ctx, now)
	var notifyErr, exportErr error
	if collectErr == nil && s.options.Publish != nil && now.Truncate(NotificationInterval).After(s.started.Truncate(NotificationInterval)) {
		notifyErr = s.notify(ctx, now)
	}
	if s.options.Export != nil && s.options.Dataset != "" {
		exportErr = s.export(ctx, now)
	}
	return errors.Join(collectErr, notifyErr, exportErr)
}

type notification struct {
	DisplayName string  `json:"budgetDisplayName"`
	Current     float64 `json:"alertThresholdExceeded,omitempty"`
	Forecast    float64 `json:"forecastThresholdExceeded,omitempty"`
	Cost        float64 `json:"costAmount"`
	Start       string  `json:"costIntervalStart"`
	Amount      float64 `json:"budgetAmount"`
	AmountType  string  `json:"budgetAmountType"`
	Currency    string  `json:"currencyCode"`
}

func (s *Service) notify(ctx context.Context, now time.Time) error {
	slot := now.Truncate(NotificationInterval).Unix()
	rows, err := s.db.QueryContext(ctx, `SELECT b.account, b.spec FROM billing_budgets b
		LEFT JOIN billing_notifications n ON n.budget = b.name
		WHERE n.slot IS NULL OR n.slot < ? ORDER BY b.name`, slot)
	if err != nil {
		return err
	}
	type pending struct {
		account string
		budget  *pb.Budget
	}
	var budgets []pending
	for rows.Next() {
		var account string
		var raw []byte
		if err = rows.Scan(&account, &raw); err != nil {
			rows.Close()
			return err
		}
		b := new(pb.Budget)
		if err = proto.Unmarshal(raw, b); err != nil {
			rows.Close()
			return err
		}
		if b.GetNotificationsRule().GetPubsubTopic() != "" {
			budgets = append(budgets, pending{account, b})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, p := range budgets {
		if err := s.sendBudget(ctx, p.account, p.budget, now, slot); err != nil {
			errs = append(errs, fmt.Errorf("notify %s: %w", p.budget.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) sendBudget(ctx context.Context, account string, b *pb.Budget, now time.Time, slot int64) error {
	f := b.GetBudgetFilter()
	current, previous := periodBounds(f, now)
	if now.Before(current.start) || (!current.end.IsZero() && !now.Before(current.end)) {
		return nil
	}
	through := now.Add(time.Nanosecond)
	if !current.end.IsZero() && current.end.Before(through) {
		through = current.end
	}
	n := notification{
		DisplayName: b.GetDisplayName(), Start: current.start.UTC().Format(time.RFC3339),
		AmountType: "SPECIFIED_AMOUNT", Currency: currency,
	}
	var err error
	n.Cost, err = s.spend(ctx, account, b, period{current.start, through})
	if err != nil {
		return err
	}
	if money := b.GetAmount().GetSpecifiedAmount(); money != nil {
		n.Amount = float64(money.GetUnits()) + float64(money.GetNanos())/1e9
	} else {
		n.AmountType = "LAST_MONTH_COST"
		if f.GetCalendarPeriod() == pb.CalendarPeriod_QUARTER || f.GetCalendarPeriod() == pb.CalendarPeriod_YEAR {
			n.AmountType = "LAST_PERIODS_COST"
		}
		n.Amount, err = s.spend(ctx, account, b, previous)
		if err != nil {
			return err
		}
	}
	n.Current, n.Forecast = thresholds(b.GetThresholdRules(), n.Amount, n.Cost, forecast(n.Cost, current, now))
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	_, id, _ := strings.Cut(b.GetName(), "/budgets/")
	attrs := map[string]string{"billingAccountId": accountID(account), "budgetId": id, "schemaVersion": "1.0"}
	if err := s.options.Publish(ctx, b.GetNotificationsRule().GetPubsubTopic(), body, attrs); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO billing_notifications(budget, slot) VALUES (?, ?)
		ON CONFLICT(budget) DO UPDATE SET slot = excluded.slot`, b.GetName(), slot)
	return err
}

func (s *Service) spend(ctx context.Context, account string, b *pb.Budget, p period) (float64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.record FROM billing_usage u
		LEFT JOIN billing_accounts a ON a.name = u.account
		WHERE (u.account = ? OR a.master = ?) AND u.end_ns >= ? AND u.start_ns < ? ORDER BY u.id`,
		account, account, p.start.UnixNano(), p.end.UnixNano())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var cost float64
	f, skus := b.GetBudgetFilter(), budgetSKUs(b)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		u, err := readUsage(raw)
		if err != nil {
			return 0, err
		}
		if matches(f, skus, u, gcplocal.ProjectNumber(u.Project)) {
			cost += netCost(f, u) * periodShare(u, p)
		}
	}
	return cost, rows.Err()
}

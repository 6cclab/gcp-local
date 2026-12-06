package billing

import (
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/protobuf/types/known/structpb"
)

var pacific, _ = time.LoadLocation("America/Los_Angeles")

type period struct{ start, end time.Time }

func dateStart(d *date.Date) time.Time {
	return time.Date(int(d.GetYear()), time.Month(d.GetMonth()), int(d.GetDay()), 0, 0, 0, 0, pacific)
}

func periodBounds(f *pb.Filter, now time.Time) (current, previous period) {
	if custom := f.GetCustomPeriod(); custom != nil {
		current.start = dateStart(custom.GetStartDate())
		if custom.GetEndDate() != nil {
			current.end = dateStart(custom.GetEndDate()).AddDate(0, 0, 1)
		}
		return current, previous
	}
	now = now.In(pacific)
	months := 1
	switch f.GetCalendarPeriod() {
	case pb.CalendarPeriod_QUARTER:
		months = 3
	case pb.CalendarPeriod_YEAR:
		months = 12
	}
	month := (int(now.Month())-1)/months*months + 1
	start := time.Date(now.Year(), time.Month(month), 1, 0, 0, 0, 0, pacific)
	return period{start, start.AddDate(0, months, 0)}, period{start.AddDate(0, -months, 0), start}
}

func matches(f *pb.Filter, skus []string, u Usage, projectNumber string) bool {
	if p := f.GetProjects(); len(p) != 0 && !slices.Contains(p, "projects/"+u.Project) && !slices.Contains(p, "projects/"+projectNumber) {
		return false
	}
	service := "services/" + u.Service
	if len(f.GetServices()) != 0 && !slices.Contains(f.GetServices(), service) {
		return false
	}
	if len(skus) != 0 && !slices.Contains(skus, u.SKU) && !slices.Contains(skus, service+"/skus/"+u.SKU) {
		return false
	}
	if a := f.GetResourceAncestors(); len(a) != 0 && !slices.ContainsFunc(a, func(name string) bool { return slices.Contains(u.Ancestors, name) }) {
		return false
	}
	if a := f.GetSubaccounts(); len(a) != 0 && !slices.Contains(a, u.Account) {
		return false
	}
	for key, values := range f.GetLabels() {
		value, ok := u.Labels[key]
		if !ok {
			return false
		}
		found := false
		for _, v := range values.GetValues() {
			if label, ok := v.GetKind().(*structpb.Value_StringValue); ok && label.StringValue == value {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func netCost(f *pb.Filter, u Usage) float64 {
	cost := u.Cost
	for kind, amount := range u.Credits {
		switch f.GetCreditTypesTreatment() {
		case pb.Filter_EXCLUDE_ALL_CREDITS:
		case pb.Filter_INCLUDE_SPECIFIED_CREDITS:
			if slices.Contains(f.GetCreditTypes(), kind) {
				cost += amount
			}
		default:
			cost += amount
		}
	}
	return cost
}

func periodShare(u Usage, p period) float64 {
	if u.Start.Equal(u.End) {
		if !u.Start.Before(p.start) && u.Start.Before(p.end) {
			return 1
		}
		return 0
	}
	start, end := u.Start, u.End
	if start.Before(p.start) {
		start = p.start
	}
	if end.After(p.end) {
		end = p.end
	}
	return max(0, end.Sub(start).Seconds()) / u.End.Sub(u.Start).Seconds()
}

func forecast(cost float64, p period, now time.Time) float64 {
	if p.end.IsZero() || !now.After(p.start) {
		return 0
	}
	if !now.Before(p.end) {
		return cost
	}
	return cost * p.end.Sub(p.start).Seconds() / now.Sub(p.start).Seconds()
}

func thresholds(rules []*pb.ThresholdRule, amount, cost, prediction float64) (current, projected float64) {
	for _, rule := range rules {
		p := rule.GetThresholdPercent()
		if rule.GetSpendBasis() == pb.ThresholdRule_FORECASTED_SPEND {
			if prediction > 0 && prediction >= p*amount {
				projected = max(projected, p)
			}
		} else if cost > 0 && cost >= p*amount {
			current = max(current, p)
		}
	}
	return current, projected
}

func accountID(name string) string { return strings.TrimPrefix(name, "billingAccounts/") }

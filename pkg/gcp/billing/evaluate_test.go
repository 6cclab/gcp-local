package billing

import (
	"math"
	"testing"
	"time"

	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestPeriodBounds(t *testing.T) {
	now := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		kind  pb.CalendarPeriod
		start string
		end   string
		prior string
	}{
		{pb.CalendarPeriod_CALENDAR_PERIOD_UNSPECIFIED, "2026-04-01T07:00:00Z", "2026-05-01T07:00:00Z", "2026-03-01T08:00:00Z"},
		{pb.CalendarPeriod_QUARTER, "2026-04-01T07:00:00Z", "2026-07-01T07:00:00Z", "2026-01-01T08:00:00Z"},
		{pb.CalendarPeriod_YEAR, "2026-01-01T08:00:00Z", "2027-01-01T08:00:00Z", "2025-01-01T08:00:00Z"},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			current, prior := periodBounds(&pb.Filter{UsagePeriod: &pb.Filter_CalendarPeriod{CalendarPeriod: tc.kind}}, now)
			if current.start.UTC().Format(time.RFC3339) != tc.start || current.end.UTC().Format(time.RFC3339) != tc.end ||
				prior.start.UTC().Format(time.RFC3339) != tc.prior || !prior.end.Equal(current.start) {
				t.Fatalf("period %v, previous %v", current, prior)
			}
		})
	}
	custom := &pb.CustomPeriod{StartDate: &date.Date{Year: 2026, Month: 3, Day: 7}, EndDate: &date.Date{Year: 2026, Month: 3, Day: 8}}
	filter := &pb.Filter{UsagePeriod: &pb.Filter_CustomPeriod{CustomPeriod: custom}}
	p, _ := periodBounds(filter, now)
	if p.end.Sub(p.start) != 47*time.Hour {
		t.Fatalf("custom period crossing daylight saving: %v", p)
	}
	custom.EndDate = nil
	p, _ = periodBounds(filter, now)
	if !p.end.IsZero() {
		t.Fatalf("open-ended custom period: %v", p)
	}
}

func TestBudgetFilters(t *testing.T) {
	f := &pb.Filter{
		Projects: []string{"projects/123"}, Services: []string{"services/compute"},
		ResourceAncestors:    []string{"folders/456"},
		Labels:               map[string]*structpb.ListValue{"team": {Values: []*structpb.Value{structpb.NewStringValue("app")}}},
		CreditTypesTreatment: pb.Filter_INCLUDE_SPECIFIED_CREDITS, CreditTypes: []string{"PROMOTION"},
	}
	u := Usage{Project: "my-project", Service: "compute", SKU: "cores", Ancestors: []string{"folders/456", "organizations/789"},
		Labels: map[string]string{"team": "app"}, Cost: 100, Credits: map[string]float64{"PROMOTION": -12, "FREE_TIER": -3}}
	skus := []string{"services/compute/skus/cores"}
	if !matches(f, skus, u, "123") || netCost(f, u) != 88 {
		t.Fatal("matching filters and selected credit should yield 88")
	}
	for name, change := range map[string]func(*Usage){
		"service":  func(u *Usage) { u.Service = "storage" },
		"SKU":      func(u *Usage) { u.SKU = "memory" },
		"label":    func(u *Usage) { u.Labels = map[string]string{"team": "ops"} },
		"ancestor": func(u *Usage) { u.Ancestors = nil },
	} {
		t.Run(name, func(t *testing.T) {
			other := u
			change(&other)
			if matches(f, skus, other, "123") {
				t.Fatal("unexpected match")
			}
		})
	}
	if matches(f, skus, u, "124") {
		t.Fatal("matched another project")
	}
	f.CreditTypesTreatment = pb.Filter_EXCLUDE_ALL_CREDITS
	if netCost(f, u) != 100 || netCost(nil, u) != 85 {
		t.Fatal("wrong excluded or default credit treatment")
	}
}

func TestThresholdsAndForecast(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := period{now, now.Add(20 * time.Hour)}
	rules := []*pb.ThresholdRule{
		{ThresholdPercent: .9, SpendBasis: pb.ThresholdRule_CURRENT_SPEND},
		{ThresholdPercent: .5},
		{ThresholdPercent: 1.2, SpendBasis: pb.ThresholdRule_FORECASTED_SPEND},
	}
	for _, tc := range []struct{ cost, current, projected float64 }{
		{49, 0, 0}, {50, .5, 0}, {60, .5, 1.2}, {90, .9, 1.2},
	} {
		prediction := forecast(tc.cost, p, now.Add(10*time.Hour))
		current, projected := thresholds(rules, 100, tc.cost, prediction)
		if math.Abs(prediction-tc.cost*2) > 1e-9 || current != tc.current || projected != tc.projected {
			t.Errorf("cost %g: forecast %g, thresholds %g / %g", tc.cost, prediction, current, projected)
		}
	}
	if forecast(40, p, now) != 0 || forecast(40, p, p.end) != 40 {
		t.Fatal("unexpected projection at period boundary")
	}
	if got := periodShare(Usage{Start: now.Add(-time.Hour), End: now.Add(time.Hour)}, p); got != .5 {
		t.Fatalf("overlapping usage share = %g", got)
	}
}

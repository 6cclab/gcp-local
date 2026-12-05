package billing

import (
	"math"
	"testing"

	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	money "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAccountNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		want codes.Code
	}{
		{DefaultAccount, codes.OK},
		{"billingAccounts/ABCDEF-012345-6789AB", codes.OK},
		{"ABCDEF-012345-6789AB", codes.InvalidArgument},
		{"billingAccounts/abcdef-012345-6789AB", codes.InvalidArgument},
		{"billingAccounts/ABCDEG-012345-6789AB", codes.InvalidArgument},
		{"billingAccounts/ABCDEF-01234-6789AB", codes.InvalidArgument},
		{"billingAccounts/ABCDEF-012345-6789AB/extra", codes.InvalidArgument},
	} {
		if got := status.Code(validateAccountName(tc.name)); got != tc.want {
			t.Errorf("validateAccountName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBudgetValidation(t *testing.T) {
	specified := func(currency string) *pb.BudgetAmount {
		return &pb.BudgetAmount{BudgetAmount: &pb.BudgetAmount_SpecifiedAmount{
			SpecifiedAmount: &money.Money{CurrencyCode: currency, Units: 10},
		}}
	}
	lastPeriod := &pb.BudgetAmount{BudgetAmount: &pb.BudgetAmount_LastPeriodAmount{LastPeriodAmount: &pb.LastPeriodAmount{}}}
	for _, tc := range []struct {
		name    string
		amount  *pb.BudgetAmount
		percent float64
		want    codes.Code
	}{
		{"specified", specified("USD"), 0.5, codes.OK},
		{"default currency", specified(""), 1.5, codes.OK},
		{"last period", lastPeriod, 1, codes.OK},
		{"missing", nil, 1, codes.InvalidArgument},
		{"empty amount", &pb.BudgetAmount{}, 1, codes.InvalidArgument},
		{"wrong currency", specified("EUR"), 1, codes.InvalidArgument},
		{"zero threshold", specified("USD"), 0, codes.InvalidArgument},
		{"negative threshold", specified("USD"), -0.5, codes.InvalidArgument},
		{"invalid threshold", specified("USD"), math.NaN(), codes.InvalidArgument},
		{"infinite threshold", specified("USD"), math.Inf(1), codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &pb.Budget{Amount: tc.amount, ThresholdRules: []*pb.ThresholdRule{{ThresholdPercent: tc.percent}}}
			if got := status.Code(validateBudget(b)); got != tc.want {
				t.Fatalf("validateBudget = %v, want %v", got, tc.want)
			}
		})
	}
}

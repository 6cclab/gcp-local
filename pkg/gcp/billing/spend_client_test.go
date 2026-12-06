package billing

import (
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPreviousPeriodSpendWithSKUFilter(t *testing.T) {
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	var update notification
	s, err := OpenWithOptions(t.TempDir(), Options{
		Now: func() time.Time { return now },
		Publish: func(_ context.Context, _ string, data []byte, _ map[string]string) error {
			return json.Unmarshal(data, &update)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.random = rand.New(rand.NewSource(42))
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	request := func(h http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		out := httptest.NewRecorder()
		h.ServeHTTP(out, r)
		if out.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, out.Code, out.Body)
		}
		return out
	}
	budgets := "/v1/" + DefaultAccount + "/budgets"
	out := request(h, "POST", budgets, `{
		"amount":{"lastPeriodAmount":{}},
		"budgetFilter":{"skus":["cpu"]},
		"thresholdRules":[{"thresholdPercent":0.5,"spendBasis":"CURRENT_SPEND"}],
		"notificationsRule":{"pubsubTopic":"projects/my-project/topics/budgets","schemaVersion":"1.0"}
	}`, 200)
	var resource struct{ Name string }
	if err := json.Unmarshal(out.Body.Bytes(), &resource); err != nil {
		t.Fatal(err)
	}
	path := "/v1/" + resource.Name
	out = request(h, "GET", path, "", 200)
	if !strings.Contains(out.Body.String(), `"skus":["cpu"]`) {
		t.Fatalf("missing SKU filter in budget: %s", out.Body)
	}
	out = request(h, "PATCH", path+"?updateMask=budgetFilter.skus", `{"budgetFilter":{"skus":["core"]}}`, 200)
	if !strings.Contains(out.Body.String(), `"skus":["core"]`) {
		t.Fatalf("SKU filter after patch: %s", out.Body)
	}
	out = request(h, "GET", budgets, "", 200)
	if !strings.Contains(out.Body.String(), `"skus":["core"]`) {
		t.Fatalf("missing SKU filter in budget list: %s", out.Body)
	}
	local := s.LocalHandler()
	request(local, "POST", "/billing/usage", `{"project":"my-project","service":"compute","sku":"core","cost":100,"start":"2026-03-31T18:00:00Z"}`, 204)
	request(local, "POST", "/billing/usage", `{"project":"my-project","service":"compute","sku":"core","cost":65}`, 204)
	request(local, "POST", "/billing/usage", `{"project":"my-project","service":"compute","sku":"memory","cost":200}`, 204)
	now = now.Add(NotificationInterval)
	if err := s.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if update.Amount != 100 || update.Cost != 65 || update.Current != .5 || update.AmountType != "LAST_MONTH_COST" {
		t.Fatalf("last period update = %+v", update)
	}
}

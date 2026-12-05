package elbv2

import (
	"net/http/httptest"
	"testing"
)

func TestRulePatterns(t *testing.T) {
	req := httptest.NewRequest("GET", "http://API.Example.Test.localhost:1234/v1/items?q=Hello&color=Blue", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Add("X-Custom", "aBc")
	for _, test := range []struct {
		condition fields
		want      bool
	}{
		{fields{"Field": "host-header", "Values": []any{"*.example.test"}}, true},
		{fields{"Field": "path-pattern", "PathPatternConfig": fields{"RegexValues": []any{`^/v[0-9]+/items$`}}}, true},
		{fields{"Field": "path-pattern", "Values": []any{"/v1/Items"}}, false},
		{fields{"Field": "http-header", "HttpHeaderConfig": fields{"HttpHeaderName": "x-custom", "Values": []any{"a?c"}}}, true},
		{fields{"Field": "http-request-method", "HttpRequestMethodConfig": fields{"Values": []any{"get"}}}, false},
		{fields{"Field": "query-string", "QueryStringConfig": fields{"Values": []any{map[string]any{"Key": "C*", "Value": "bl?e"}}}}, true},
		{fields{"Field": "source-ip", "SourceIpConfig": fields{"Values": []any{"10.0.0.0/8"}}}, false},
	} {
		t.Run(test.condition.str("Field"), func(t *testing.T) {
			if got := matches(test.condition, req); got != test.want {
				t.Fatalf("matched %v = %t, want %t", test.condition, got, test.want)
			}
		})
	}
}

func TestInvalidRuleConditions(t *testing.T) {
	for _, condition := range []map[string]any{
		{"Field": "source-ip", "Values": []any{"127.0.0.1"}},
		{"Field": "path-pattern", "RegexValues": []any{"["}},
		{"Field": "http-header", "Values": []any{"x"}},
		{"Field": "query-string", "QueryStringConfig": fields{"Values": []any{map[string]any{"Key": "missing-value"}}}},
	} {
		if err := validateConditions([]any{condition}); err == nil {
			t.Errorf("accepted invalid condition %v", condition)
		}
	}
}

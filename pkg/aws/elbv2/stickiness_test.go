package elbv2

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestApplicationCookieStickiness(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := Open(t.TempDir(), func() time.Time { return now })
	t.Cleanup(func() { s.Close() })
	group := &resource{
		ARN: "target-group", Data: fields{"TargetType": "ip", "HealthCheckEnabled": true},
		Attributes: map[string]string{"stickiness.enabled": "true", "stickiness.type": "app_cookie",
			"stickiness.app_cookie.cookie_name": "session", "stickiness.app_cookie.duration_seconds": "5"},
		Targets: []*target{
			{Description: TargetDescription{Id: ptr("127.0.0.1"), Port: ptr(8080)}, State: "healthy"},
			{Description: TargetDescription{Id: ptr("127.0.0.1"), Port: ptr(8081)}, State: "healthy"},
		},
	}
	q := session{Service: s, items: resources{group.ARN: group}}
	newRequest := func() *http.Request { return httptest.NewRequest("GET", "http://app.example.test/", nil) }
	out := httptest.NewRecorder()
	action := fields{"TargetGroupArn": group.ARN}
	_, selected := q.destination(action, out, newRequest(), "127.0.0.1:12345")
	s.appSticky(out, group, selected, &http.Response{Header: http.Header{"Set-Cookie": {"session=from-backend; Path=/"}}})
	response := out.Result()
	defer response.Body.Close()
	cookies := response.Cookies()
	if len(cookies) != 1 || cookies[0].Name != appStickyName {
		t.Fatalf("stickiness cookies %v", cookies)
	}
	req := newRequest()
	req.AddCookie(cookies[0])
	req.AddCookie(&http.Cookie{Name: "session", Value: "from-backend"})
	_, repeated := q.destination(action, httptest.NewRecorder(), req, "127.0.0.1:12345")
	if targetKey(repeated.Description) != targetKey(selected.Description) {
		t.Fatal("request with both cookies did not stay on the original target")
	}
	now = now.Add(5 * time.Second)
	_, expired := q.destination(action, httptest.NewRecorder(), req, "127.0.0.1:12345")
	if targetKey(expired.Description) == targetKey(selected.Description) {
		t.Fatal("request still used expired stickiness")
	}
}

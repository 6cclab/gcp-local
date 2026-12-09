package scheduler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/scheduler/apiv1/schedulerpb"
	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/gcp/oidc"
)

type redirect struct{ to *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestJobTokenVerifiesAgainstGcpLocalKeys(t *testing.T) {
	e := newEnv(t)
	e.clock.mu.Lock()
	e.clock.t = time.Now().Truncate(time.Minute).Add(30 * time.Second) // Google's validator reads the wall clock
	e.clock.mu.Unlock()
	signer, err := oidc.Open(t.TempDir(), e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.close()
	e.idTokens = signer
	e.open()
	certs := httptest.NewServer(http.StripPrefix("/oauth2", signer.Handler(nil)))
	defer certs.Close()
	u, _ := url.Parse(certs.URL)
	validator, err := idtoken.NewValidator(context.Background(), option.WithHTTPClient(&http.Client{Transport: redirect{u}}))
	if err != nil {
		t.Fatal(err)
	}

	e.httpJob("signed", "* * * * *", nil)
	e.advance(time.Minute)
	token := strings.TrimPrefix(e.next().header.Get("Authorization"), "Bearer ")
	audience := e.target.URL + "/signed" // the job's URL, when it names no audience
	payload, err := validator.Validate(e.ctx, token, audience)
	if err != nil || payload.Issuer != oidc.Issuer {
		t.Fatalf("Google's validator refused the job's token: %v", err)
	}
	if c, err := signer.VerifyOIDC(token, audience); err != nil || c.Email != "cron@my-project.iam.gserviceaccount.com" {
		t.Errorf("VerifyOIDC: %v %v", c, err)
	}
	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + parts[1][:len(parts[1])-2] + "AA." + parts[2]
	if _, err := validator.Validate(e.ctx, tampered, audience); err == nil {
		t.Error("a tampered token passed Google's validator")
	}
}

// Cloud Scheduler doesn't run what it missed while it was down: a restart
// skips to the next scheduled time. (The one exception Google documents is
// re-enabling the Cloud Scheduler API itself, which isn't a gcp-local state.)
func TestRestartSkipsMissedRuns(t *testing.T) {
	e := newEnv(t)
	e.httpJob("hourly", "0 * * * *", nil)
	e.close()
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(3*time.Hour + 10*time.Minute) // stopped across three hourly runs
	e.clock.mu.Unlock()
	e.open()
	j, err := e.client.GetJob(e.ctx, &schedulerpb.GetJobRequest{Name: parent + "/jobs/hourly"})
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC); !j.ScheduleTime.AsTime().Equal(want) {
		t.Errorf("next run %v, want %v", j.ScheduleTime.AsTime(), want)
	}
	if j.LastAttemptTime != nil {
		t.Errorf("a missed run ran: %v", j.LastAttemptTime)
	}
	select {
	case c := <-e.calls:
		t.Errorf("a missed run was sent: %+v", c)
	default:
	}
}

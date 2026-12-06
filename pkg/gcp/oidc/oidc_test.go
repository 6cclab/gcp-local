package oidc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"
)

// redirect sends every request, whatever its host, to the test server: the
// idtoken validator's certs URL is fixed at www.googleapis.com.
type redirect struct{ to *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestGoogleValidatorAcceptsTokens(t *testing.T) {
	s, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// The gateway mounts the handler at /oauth2.
	srv := httptest.NewServer(http.StripPrefix("/oauth2", s.Handler(nil)))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	v, err := idtoken.NewValidator(context.Background(), option.WithHTTPClient(&http.Client{Transport: redirect{u}}))
	if err != nil {
		t.Fatal(err)
	}

	token := s.IDToken("worker@p.iam.gserviceaccount.com", "https://app.example", time.Now())
	payload, err := v.Validate(context.Background(), token, "https://app.example")
	if err != nil {
		t.Fatalf("a token gcp-local signed failed Google's validator: %v", err)
	}
	if payload.Issuer != Issuer || payload.Audience != "https://app.example" {
		t.Errorf("payload: %+v", payload)
	}

	// A token with a changed claim keeps its old signature.
	parts := strings.Split(token, ".")
	forged := &Signer{key: s.key, kid: s.kid, now: s.now}
	other := strings.Split(forged.IDToken("admin@p.iam.gserviceaccount.com", "https://app.example", time.Now()), ".")
	tampered := parts[0] + "." + other[1] + "." + parts[2]
	if _, err := v.Validate(context.Background(), tampered, "https://app.example"); err == nil {
		t.Error("a token with changed claims passed Google's validator")
	}
	if _, err := v.Validate(context.Background(), token, "https://other.example"); err == nil {
		t.Error("a token passed for the wrong audience")
	}
	// A token from another signer (another key, so another kid) fails.
	elsewhere, _ := Open(t.TempDir(), nil)
	if _, err := v.Validate(context.Background(), elsewhere.IDToken("a@p.iam.gserviceaccount.com", "https://app.example", time.Now()), ""); err == nil {
		t.Error("a token from another key passed Google's validator")
	}
}

func TestVerifyOIDC(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	dir := t.TempDir()
	s, err := Open(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	token := s.IDToken("worker@p.iam.gserviceaccount.com", "https://app.example", now)

	c, err := s.VerifyOIDC(token, "https://app.example")
	if err != nil || c.Email != "worker@p.iam.gserviceaccount.com" || !c.EmailVerified || c.Issuer != Issuer {
		t.Fatalf("VerifyOIDC: %+v %v", c, err)
	}
	if _, err := s.VerifyOIDC(token, ""); err != nil {
		t.Errorf("an empty audience should skip the audience check: %v", err)
	}
	if _, err := s.VerifyOIDC(token, "https://other.example"); err == nil {
		t.Error("the wrong audience passed")
	}
	parts := strings.Split(token, ".")
	if _, err := s.VerifyOIDC(parts[0]+"."+parts[1]+"x."+parts[2], ""); err == nil {
		t.Error("a tampered payload passed")
	}
	if _, err := s.VerifyOIDC(parts[0]+"."+parts[1]+"."+parts[2][:len(parts[2])-4]+"AAAA", ""); err == nil {
		t.Error("a tampered signature passed")
	}
	if _, err := s.VerifyOIDC("not.a.token", ""); err == nil {
		t.Error("garbage passed")
	}

	// The key survives a restart, so earlier tokens still verify.
	again, err := Open(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.VerifyOIDC(token, ""); err != nil {
		t.Errorf("a token failed after reopening: %v", err)
	}

	now = now.Add(TokenLifetime)
	if _, err := s.VerifyOIDC(token, ""); err == nil {
		t.Error("an expired token passed")
	}
}

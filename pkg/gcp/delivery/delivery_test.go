package delivery

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/code"
)

func TestBackoff(t *testing.T) {
	// The example Cloud Tasks and Cloud Scheduler document.
	for i, want := range []time.Duration{10, 20, 40, 80, 160, 240, 300, 300} {
		if got := Backoff(i+1, 10*time.Second, 300*time.Second, 3); got != want*time.Second {
			t.Errorf("retry %d: %s, want %s", i+1, got, want*time.Second)
		}
	}
	if got := Backoff(10000, time.Second, time.Hour, 16); got != time.Hour {
		t.Errorf("far out: %s", got)
	}
}

func TestHTTPStatus(t *testing.T) {
	for httpCode, want := range map[int]code.Code{200: code.Code_OK, 204: code.Code_OK, 404: code.Code_NOT_FOUND, 429: code.Code_RESOURCE_EXHAUSTED, 500: code.Code_INTERNAL, 503: code.Code_UNAVAILABLE} {
		if got := HTTPStatus(httpCode).Code; got != int32(want) {
			t.Errorf("%d: %v", httpCode, code.Code(got))
		}
	}
}

func TestIDToken(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	const email, audience = "sa@p.iam.gserviceaccount.com", "https://app"
	token := IDToken(email, audience, now)
	if got, err := VerifyOIDC(token, audience, now); err != nil || got != email {
		t.Fatalf("verified identity: %q, %v", got, err)
	}
	if _, err := VerifyOIDC(token, "https://another-app", now); err == nil {
		t.Fatal("accepted a different audience")
	}
	if _, err := VerifyOIDC(token, audience, now.Add(time.Hour)); err == nil {
		t.Fatal("accepted an expired token")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatal(parts)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c map[string]any
	json.Unmarshal(raw, &c)
	if c["email"] != "sa@p.iam.gserviceaccount.com" || c["aud"] != "https://app" || c["exp"] != float64(now.Add(time.Hour).Unix()) {
		t.Errorf("claims: %v", c)
	}
	parts[2] = base64.RawURLEncoding.EncodeToString([]byte("forged-signature"))
	if _, err := VerifyOIDC(strings.Join(parts, "."), audience, now); err == nil {
		t.Fatal("accepted a forged signature")
	}
}

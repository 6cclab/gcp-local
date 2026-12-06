package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFirebaseEnv(t *testing.T) {
	env := firebaseEnv(map[string]string{
		"gateway": "http://localhost:9000", "functions": "http://localhost:9003", "run": "http://localhost:9006",
	})
	for _, want := range []string{
		"FIREBASE_FUNCTIONS_V2_URL=http://localhost:9003",
		"CLOUD_RUN_URL=http://localhost:9006",
		"FIREBASE_API_URL=http://localhost:9000/firebase",
		"FIREBASE_TOKEN_URL=http://localhost:9000/oauth_refresh",
		"FIREBASE_SERVICE_USAGE_URL=http://localhost:9000/service_usage",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s in %v", want, env)
		}
	}
	// A service that isn't running isn't pointed at.
	for _, e := range env {
		if strings.HasPrefix(e, "FIREBASE_PUBSUB_URL=") {
			t.Errorf("Pub/Sub isn't running: %s", e)
		}
	}
}

func TestFirebaseConfig(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	// What the CLI stored before is kept; a stale Runtime Config entry isn't.
	existing := `{"apiEnablementCache":{"my-project":{"localhost":true,"runtimeconfig.googleapis.com":true}},"motd":{"message":"hi"},"activeProjects":{"/app":"my-project"}}`
	data, err := firebaseConfig([]byte(existing), []string{"my-project", "other"}, now)
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		User   struct{ Email string }
		Tokens struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			ExpiresAt    int64  `json:"expires_at"`
			Scopes       []string
		}
		Usage          bool
		Motd           map[string]any
		Cache          map[string]map[string]bool `json:"apiEnablementCache"`
		ActiveProjects map[string]string
	}
	if err := json.Unmarshal(data, &conf); err != nil {
		t.Fatal(err)
	}
	if conf.User.Email == "" || conf.Tokens.AccessToken == "" || conf.Tokens.RefreshToken == "" ||
		conf.Tokens.ExpiresAt <= now.UnixMilli() || !slices.Contains(conf.Tokens.Scopes, "https://www.googleapis.com/auth/cloud-platform") {
		t.Errorf("sign-in: %+v %+v", conf.User, conf.Tokens)
	}
	if conf.Usage || conf.Motd["fetched"] != float64(now.UnixMilli()) || conf.Motd["message"] != "hi" {
		t.Errorf("usage %v, motd %v", conf.Usage, conf.Motd)
	}
	for _, p := range []string{"my-project", "other"} {
		if !conf.Cache[p]["cloudbuild.googleapis.com"] || !conf.Cache[p]["cloudscheduler.googleapis.com"] || !conf.Cache[p][runtimeConfigAPI] {
			t.Errorf("%s: %v", p, conf.Cache[p])
		}
	}
	if !conf.Cache["my-project"]["localhost"] || conf.ActiveProjects["/app"] != "my-project" {
		t.Errorf("kept: %v %v", conf.Cache, conf.ActiveProjects)
	}
	if _, err := firebaseConfig([]byte("{not json"), nil, now); err == nil {
		t.Error("a broken file is reported")
	}
}

func TestFirebaseProject(t *testing.T) {
	for args, want := range map[string]string{
		"deploy --only functions --project p1": "p1",
		"deploy --project=p2":                  "p2",
		"deploy -P p3 --only functions":        "p3",
		"deploy --only functions":              "",
		"deploy -- --project p4":               "",
	} {
		if got := firebaseProject(strings.Fields(args)); got != want {
			t.Errorf("%q: %q, want %q", args, got, want)
		}
	}
}

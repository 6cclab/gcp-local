package gcp

import (
	"fmt"
	"strings"
	"testing"
)

func TestPullPlan(t *testing.T) {
	show := func(plan []pullItem) string {
		var lines []string
		for _, p := range plan {
			lines = append(lines, p.image+" "+strings.Join(p.services, ","))
		}
		return strings.Join(lines, "\n")
	}
	noEnv := func(string) string { return "" }

	// Every image once; the emulator image Firestore, Datastore, the Realtime
	// Database and Bigtable share is fetched once for all four.
	plan, err := pullPlan(nil, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	want := "gcr.io/buildpacks/builder:latest functions\n" +
		"buildpacksio/pack:0.40.11 functions\n" +
		"gcr.io/google.com/cloudsdktool/google-cloud-cli:594.0.1-emulators firestore,datastore,database,bigtable\n" +
		"node:22.23.5-slim auth\n" +
		"gcr.io/cloud-spanner-emulator/emulator:1.5.59 spanner\n" +
		"ghcr.io/goccy/bigquery-emulator:0.8.1 bigquery\n" +
		"redis:7.2 redis\n" +
		"postgres:16.14 sql\n" +
		"mysql:8.0.46 sql\n" +
		"postgres:13 alloydb\n" +
		"postgres:14 alloydb\n" +
		"postgres:15 alloydb\n" +
		"postgres:16 alloydb\n" +
		"postgres:17 alloydb\n" +
		"postgres:18 alloydb"
	if got := show(plan); got != want {
		t.Errorf("all:\n%s\nwant:\n%s", got, want)
	}

	// Named services only, with the images the environment chooses.
	env := map[string]string{envFirestoreImage: "example.com/firestore:1"}
	plan, err = pullPlan([]string{"firestore", "redis"}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if got := show(plan); got != "example.com/firestore:1 firestore\nredis:7.2 redis" {
		t.Errorf("some:\n%s", got)
	}

	_, err = pullPlan([]string{"pubsub"}, noEnv)
	if err == nil || !strings.Contains(fmt.Sprint(err), "pubsub doesn't run Docker images. These do: functions, firestore") {
		t.Errorf("unknown service: %v", err)
	}
}

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"gcp-local/pkg/containers"
	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/redis"
)

func init() {
	examples = append(examples, example{
		dir: "redis", files: []string{"main.tf"}, resources: 6, docker: true,
		imports: []importCheck{
			{"google_redis_instance.sessions", "projects/my-project/locations/europe-west1/instances/sessions", []string{`"allkeys-lru"`, `"REDIS_7_0"`, "auth_enabled"}},
			{"google_redis_instance.queue", "projects/my-project/locations/europe-west1/instances/queue", []string{`"TWELVE_HOURS"`, `"READ_REPLICAS_ENABLED"`, `"europe-west1-c"`, `"SERVER_AUTHENTICATION"`, "maintenance_policy", "customer_managed_key"}},
		},
		applyAfterImport: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/instances", base+slices.Index(gcplocal.ServiceNames, "redis"))
		},
		listKey:    "instances",
		afterApply: checkRedis,
	})
}

// checkRedis talks to the servers Terraform made, at the host and port the
// instances report: the session cache wants its AUTH string, and what's
// written to the queue store is readable at its read endpoint.
func checkRedis(t *testing.T, base int, output func(string) string) {
	if output("sessions_host") != containers.HostName {
		t.Errorf("sessions_host: %s", output("sessions_host"))
	}
	sessions := net.JoinHostPort(output("sessions_host"), output("sessions_port"))
	auth := output("sessions_auth_string")
	do := func(addr, password string, args ...string) (string, error) {
		return redis.RESP{}.Do(context.Background(), addr, password, args...)
	}
	if _, err := do(sessions, "", "GET", "user"); err == nil || !strings.Contains(err.Error(), "NOAUTH") {
		t.Errorf("a command without the AUTH string: %v", err)
	}
	if _, err := do(sessions, "not-the-string", "GET", "user"); err == nil {
		t.Error("a wrong AUTH string was accepted")
	}
	if out, err := do(sessions, auth, "SET", "user", "ann"); err != nil || out != "OK" {
		t.Fatalf("SET: %q %v", out, err)
	}
	if out, err := do(sessions, auth, "GET", "user"); err != nil || out != "ann" {
		t.Errorf("GET: %q %v", out, err)
	}
	// The same host and port work from a container gcp-local runs, such
	// as a Cloud Run service.
	var fromContainer strings.Builder
	code, err := (&containers.Docker{}).Run(context.Background(), containers.Container{Image: "redis:7.0", Name: fmt.Sprintf("gcp-local-test-redis-client-%d", base),
		Command: []string{"redis-cli", "-h", output("sessions_host"), "-p", output("sessions_port"), "--no-auth-warning", "-a", auth, "GET", "user"}}, &fromContainer)
	if err != nil || code != 0 || strings.TrimSpace(fromContainer.String()) != "ann" {
		t.Errorf("GET from a container: exit %d, %v, %q", code, err, fromContainer.String())
	}
	if out, err := do(sessions, auth, "INFO", "server"); err != nil || !strings.Contains(out, "redis_version:7.0") {
		t.Errorf("sessions version: %q %v", out, err)
	}
	if out, err := do(sessions, auth, "CONFIG", "GET", "maxmemory-policy"); err != nil || out != "maxmemory-policy allkeys-lru" {
		t.Errorf("redis_configs not applied: %q %v", out, err)
	}

	roots := x509.NewCertPool()
	ca, err := base64.StdEncoding.DecodeString(output("queue_ca_base64"))
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid queue CA")
	}
	secured := redis.RESP{TLSConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	do = func(addr, password string, args ...string) (string, error) {
		return secured.Do(context.Background(), addr, password, args...)
	}
	queue := net.JoinHostPort(output("queue_host"), output("queue_port"))
	if out, err := do(queue, "", "RPUSH", "jobs", "a", "b"); err != nil || out != "2" {
		t.Fatalf("RPUSH: %q %v", out, err)
	}
	if out, err := do(queue, "", "WAIT", "2", "5000"); err != nil || out != "2" {
		t.Fatalf("queue replication: %q %v", out, err)
	}
	if out, err := do(output("queue_read_endpoint"), "", "LRANGE", "jobs", "0", "-1"); err != nil || out != "a b" {
		t.Errorf("LRANGE at the read endpoint: %q %v", out, err)
	}
	if out, err := do(queue, "", "INFO", "server"); err != nil || !strings.Contains(out, "redis_version:7.2") {
		t.Errorf("queue version: %q %v", out, err)
	}
}

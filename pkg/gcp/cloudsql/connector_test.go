package cloudsql

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1beta4"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

func TestConnectorRouting(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ca, err := dbserver.NewCA("first", now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := dbserver.NewCA("second", now)
	if err != nil {
		t.Fatal(err)
	}
	routes := []connectorRoute{
		{run: &run{ca: ca}, instance: "first", names: []string{"first.sql.localhost", "project:first"}},
		{run: &run{ca: second}, instance: "second", names: []string{"second.sql.localhost", "project:second"}},
	}
	if r := routeByName(routes, "FIRST.SQL.LOCALHOST"); r == nil || r.instance != "first" {
		t.Fatalf("SNI routed to %+v", r)
	}
	if r := routeByName(routes, "unknown.sql.localhost"); r != nil {
		t.Fatalf("unknown SNI routed to %+v", r)
	}
	pair, err := second.KeyPair(clientCertificate("project:region:first", now.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if r := routeByCertificate(routes, pair.Leaf, now); r == nil || r.instance != "second" {
		t.Fatalf("client certificate routed to %+v", r)
	}
	if r := routeByCertificate(routes, pair.Leaf, now.Add(2*time.Hour)); r != nil {
		t.Fatalf("expired client certificate routed to %+v", r)
	}
}

func TestEphemeralCertificate(t *testing.T) {
	e := newEnv(t)
	e.create("main", "POSTGRES_16")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	resp, err := e.api.Connect.GenerateEphemeralCert(project, "main", &sqladmin.GenerateEphemeralCertRequest{PublicKey: pub,
		AccessToken: "gcp-local:user:developer@example.com"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	pemCert, _ := pem.Decode([]byte(resp.EphemeralCert.Cert))
	cert, err := x509.ParseCertificate(pemCert.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := e.api.Connect.Get(project, "main").Do()
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(settings.ServerCaCert.Cert)) {
		t.Fatal("invalid CA PEM")
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: e.svc.opts.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatal(err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) || certificateIdentity(cert) != "user:developer@example.com" {
		t.Fatalf("wrong public key or IAM principal: %s", certificateIdentity(cert))
	}
	if delta := cert.NotAfter.Sub(e.svc.opts.Now()); delta < 59*time.Minute || delta > time.Hour {
		t.Errorf("certificate validity: %v", delta)
	}
	for _, bad := range []struct {
		key, token string
		code       int
	}{{"garbage", "", 400}, {pub, "unknown", 403}} {
		_, err := e.api.Connect.GenerateEphemeralCert(project, "main", &sqladmin.GenerateEphemeralCertRequest{PublicKey: bad.key, AccessToken: bad.token}).Do()
		if code, _ := apiError(t, err); code != bad.code {
			t.Errorf("got HTTP %d, want %d", code, bad.code)
		}
	}
}

func TestIAMLoginChecksIdentityFlagAndPermissions(t *testing.T) {
	e := newEnv(t)
	e.create("main", "POSTGRES_16")
	route := connectorRoute{project: project, instance: "main", run: &run{engine: "postgres"}}
	user := User{Name: "robot@my-project.iam"}
	token, _, err := e.svc.opts.Tokens.Issue("robot@my-project.iam.gserviceaccount.com", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if e.svc.iamLogin(route, user, iamServiceAccount, "", token) {
		t.Fatal("IAM login succeeded with the instance flag disabled")
	}
	e.done(e.api.Instances.Patch(project, "main", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.iam_authentication", Value: "on"}},
	}}).Do())
	for _, permitted := range []string{"cloudsql.instances.connect", "cloudsql.instances.login", "both"} {
		e.svc.opts.Allowed = func(member, permission, resource string) bool {
			return member == "serviceAccount:robot@my-project.iam.gserviceaccount.com" &&
				resource == "projects/my-project/instances/main" && (permission == permitted || permitted == "both")
		}
		if got := e.svc.iamLogin(route, user, iamServiceAccount, "", token); got != (permitted == "both") {
			t.Errorf("with %s allowed, login = %v", permitted, got)
		}
	}
	for _, bad := range []string{"unknown", "gcp-local:serviceAccount:other@my-project.iam.gserviceaccount.com", "gcp-local:user:robot@my-project.iam"} {
		if e.svc.iamLogin(route, user, iamServiceAccount, "", bad) {
			t.Errorf("IAM login accepted %q", bad)
		}
	}
}

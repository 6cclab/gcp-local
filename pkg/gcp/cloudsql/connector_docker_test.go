package cloudsql

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"fmt"
	"net"
	"net/http/httptest"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1beta4"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"net/netip"
)

func connectorEnv(t *testing.T, opts Options, bind string) (*Service, *sqladmin.Service, string, net.Addr) {
	t.Helper()
	opts.Runtime = &containers.Docker{}
	opts.StartTimeout = 90 * time.Second
	svc, err := Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	addr, err := svc.ListenConnectors(bind)
	if err != nil {
		t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	endpoint := "http://127.0.0.1:" + port + "/"
	api, err := sqladmin.NewService(t.Context(), option.WithEndpoint(endpoint), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc, api, endpoint, addr
}

func TestDockerConnector(t *testing.T) {
	dockerTest(t)
	svc, api, endpoint, addr := connectorEnv(t, Options{PrivateRange: func(_, _, _ string) (netip.Prefix, error) {
		return netip.MustParsePrefix("10.20.0.0/24"), nil
	}}, "127.0.0.1:0")
	done := doneFn(t, api)
	for _, engine := range []struct{ name, version, iamName, db string }{
		{"orders", "POSTGRES_16", "orders@example.com", "postgres"},
		{"reports", "MYSQL_8_0", "orders", "mysql"},
	} {
		ipConfig := &sqladmin.IpConfiguration{SslMode: "TRUSTED_CLIENT_CERTIFICATE_REQUIRED"}
		var dialOpts []cloudsqlconn.DialOption
		if engine.name == "orders" {
			ipConfig.Ipv4Enabled = false
			ipConfig.PrivateNetwork = "projects/my-project/global/networks/main"
			ipConfig.ForceSendFields = []string{"Ipv4Enabled"}
			dialOpts = append(dialOpts, cloudsqlconn.WithPrivateIP())
		}
		done(api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: engine.name, DatabaseVersion: engine.version, Region: "europe-west1",
			Settings: &sqladmin.Settings{Tier: "db-f1-micro", IpConfiguration: ipConfig, DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.iam_authentication", Value: "on"}}}}).Do())
		if engine.name == "orders" {
			row, err := svc.getInstance(project, engine.name, "")
			if err != nil || row["gcpLocalPort"] != nil || row["ipAddresses"].([]any)[0].(spec)["ipAddress"] != "10.20.0.1" {
				t.Fatalf("private instance: %v, %v", row, err)
			}
			_, err = (&containers.Docker{}).HostPort(t.Context(), containerName(svc.stateKey, project, engine.name), "5432")
			if err == nil {
				t.Fatal("private instance has a published port")
			}
			network, err := exec.CommandContext(t.Context(), "docker", "inspect", "--format", "{{.HostConfig.NetworkMode}}",
				containerName(svc.stateKey, project, engine.name)).CombinedOutput()
			if err != nil || strings.TrimSpace(string(network)) != "none" {
				t.Fatalf("private instance Docker network: %s, %v", network, err)
			}

		}
		done(api.Users.Insert(project, engine.name, &sqladmin.User{Name: "app", Password: "test-password"}).Do())
		if engine.name == "orders" {
			got := viaSocket(t, svc, "postgres:16", "env", "PGPASSWORD=test-password", "psql",
				"host=/cloudsql/my-project:europe-west1:orders user=app dbname=postgres", "-tAc", "SELECT 1")
			if got != "1" {
				t.Fatalf("private instance through the socket: %q", got)
			}
		}
		done(api.Users.Insert(project, engine.name, &sqladmin.User{Name: "orders@example.com", Type: iamUser}).Do())
		for _, auth := range []struct {
			name, password, token string
			denied                bool
		}{
			{"app", "test-password", "", false},
			{engine.iamName, "", "gcp-local:user:orders@example.com", false},
			{engine.iamName, "", "gcp-local:user:orders@different.example", true},
		} {
			label := engine.name + "/" + auth.name
			if auth.denied {
				label += "/different_domain"
			}
			t.Run(label, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				apiToken := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: iamcheck.AdminToken})
				opts := []cloudsqlconn.Option{
					cloudsqlconn.WithAdminAPIEndpoint(endpoint), cloudsqlconn.WithLazyRefresh(),
					cloudsqlconn.WithDialFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, addr.String())
					}),
				}
				if auth.token == "" {
					opts = append(opts, cloudsqlconn.WithTokenSource(apiToken))
				} else {
					opts = append(opts, cloudsqlconn.WithIAMAuthN(), cloudsqlconn.WithIAMAuthNTokenSources(apiToken,
						oauth2.StaticTokenSource(&oauth2.Token{AccessToken: auth.token, Expiry: time.Now().Add(time.Hour)})))
				}
				d, err := cloudsqlconn.NewDialer(ctx, opts...)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
					return d.Dial(ctx, connectionName(project, "europe-west1", engine.name), dialOpts...)
				}
				var db *sql.DB
				if engine.version == "MYSQL_8_0" {
					cfg := mysql.NewConfig()
					cfg.User, cfg.Passwd = auth.name, auth.password
					cfg.DialFunc = dial
					c, err := mysql.NewConnector(cfg)
					if err != nil {
						t.Fatal(err)
					}
					db = sql.OpenDB(c)
				} else {
					cfg, err := pgx.ParseConfig(fmt.Sprintf("host=localhost user=%s password=%s dbname=%s sslmode=disable", auth.name, quoteConnValue(auth.password), engine.db))
					if err != nil {
						t.Fatal(err)
					}
					cfg.DialFunc = dial
					db = stdlib.OpenDB(*cfg)
				}
				defer db.Close()
				var one int
				err = db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
				if auth.denied {
					if err == nil {
						t.Fatal("login accepted another domain's identity")
					}
				} else if err != nil || one != 1 {
					t.Fatalf("SELECT 1 = %d, %v", one, err)
				}
			})
		}
	}
	t.Run("without SNI", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		settings, err := api.Connect.Get(project, "orders").Do()
		if err != nil {
			t.Fatal(err)
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(key.Public())
		if err != nil {
			t.Fatal(err)
		}
		cert, err := api.Connect.GenerateEphemeralCert(project, "orders", &sqladmin.GenerateEphemeralCertRequest{
			PublicKey: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		}).Do()
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode([]byte(cert.EphemeralCert.Cert))
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(settings.ServerCaCert.Cert)) {
			t.Fatal("invalid CA bundle")
		}
		config, err := pgx.ParseConfig("host=localhost user=app password=test-password dbname=postgres sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		config.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&tls.Dialer{Config: &tls.Config{
				ServerName:         "127.0.0.1", // IP literals suppress SNI.
				InsecureSkipVerify: true,        // Verify the instance DNS name without sending it in SNI.
				Certificates:       []tls.Certificate{{Certificate: [][]byte{block.Bytes}, PrivateKey: key}},
				VerifyConnection: func(cs tls.ConnectionState) error {
					_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: settings.DnsName, Roots: roots})
					return err
				},
			}}).DialContext(ctx, "tcp", addr.String())
		}
		db := stdlib.OpenDB(*config)
		defer db.Close()
		if err := db.PingContext(ctx); err != nil {
			t.Fatal(err)
		}
	})

}

func TestDockerAuthProxy(t *testing.T) {
	dockerTest(t)
	host := "host.docker.internal"
	if runtime.GOOS == "linux" {
		host = "127.0.0.1"
	}
	svc, api, endpoint, _ := connectorEnv(t, Options{ConnectorAddress: host}, "0.0.0.0:3307")
	done := doneFn(t, api)
	done(api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "proxy-db", DatabaseVersion: "POSTGRES_16", Region: "europe-west1",
		Settings: &sqladmin.Settings{Tier: "db-f1-micro"}, RootPassword: "proxy-password"}).Do())
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	const image = "gcr.io/cloud-sql-connectors/cloud-sql-proxy:2.18.2"
	rt := &containers.Docker{}
	if err := rt.Pull(ctx, image, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	name := "gcp-local-test-auth-proxy-" + svc.stateKey
	network, clientHost := "host", "127.0.0.1"
	if runtime.GOOS != "linux" {
		network, clientHost = name, name
		if out, err := exec.CommandContext(ctx, "docker", "network", "create", network).CombinedOutput(); err != nil {
			t.Fatalf("create proxy test network: %v\n%s", err, out)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(cleanup, "docker", "network", "rm", network).CombinedOutput(); err != nil {
				t.Errorf("remove proxy test network: %v\n%s", err, out)
			}
		})
	}
	args := []string{"run", "-d", "--rm", "--name", name, "--network", network, image,
		"--address=0.0.0.0", "--port=15432", "--token=" + iamcheck.AdminToken, "--run-connection-test",
		"--sqladmin-api-endpoint=" + strings.Replace(endpoint, "127.0.0.1", host, 1),
		connectionName(project, "europe-west1", "proxy-db")}
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("start Auth Proxy: %v\n%s", err, out)
	}
	t.Cleanup(func() { rt.Stop(context.Background(), name) })
	deadline, cancelReady := context.WithTimeout(ctx, 30*time.Second)
	defer cancelReady()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		out, _ := exec.CommandContext(deadline, "docker", "logs", name).CombinedOutput()
		if bytes.Contains(out, []byte("ready for new connections")) {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.Done():
			t.Fatalf("proxy did not become ready: %s", out)
		}
	}
	netArgs := []string{"run", "--rm", "--network", network, "-e", "PGPASSWORD=proxy-password", "postgres:16",
		"psql", "-h", clientHost, "-p", "15432", "-U", "postgres", "-tAc", "SELECT 1"}
	out, err := exec.CommandContext(ctx, "docker", netArgs...).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		logs, _ := exec.CommandContext(ctx, "docker", "logs", name).CombinedOutput()
		t.Fatalf("psql through Auth Proxy: %v\n%s\n%s", err, out, logs)
	}
}

func TestDockerSSLMode(t *testing.T) {
	dockerTest(t)
	svc, api := realEnv(t, t.TempDir())
	done := doneFn(t, api)
	done(api.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "ssl", DatabaseVersion: "POSTGRES_16", Region: "europe-west1",
		RootPassword: "test-password", Settings: &sqladmin.Settings{Tier: "db-f1-micro", IpConfiguration: &sqladmin.IpConfiguration{SslMode: "ENCRYPTED_ONLY"}}}).Do())
	row, err := svc.getInstance(project, "ssl", "")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("host=localhost port=%d user=postgres password=test-password dbname=postgres", row["gcpLocalPort"])
	if err := open(t, "pgx", dsn+" sslmode=disable").Ping(); err == nil {
		t.Fatal("plaintext login accepted")
	}
	if err := open(t, "pgx", dsn+" sslmode=require").Ping(); err != nil {
		t.Fatal(err)
	}
	done(api.Instances.Patch(project, "ssl", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		IpConfiguration: &sqladmin.IpConfiguration{SslMode: "TRUSTED_CLIENT_CERTIFICATE_REQUIRED"}}}).Do())
	if err := open(t, "pgx", dsn+" sslmode=require").Ping(); err == nil {
		t.Fatal("login without client certificate accepted")
	}
	cert, err := api.SslCerts.Insert(project, "ssl", &sqladmin.SslCertsInsertRequest{CommonName: "test-client"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cert.ClientCert.CertInfo.Cert), []byte(cert.ClientCert.CertPrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn + " sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	cfg.TLSConfig.Certificates = []tls.Certificate{pair}
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	done(api.Instances.AddServerCa(project, "ssl").Do())
	cas, err := api.Instances.ListServerCas(project, "ssl").Do()
	if err != nil || len(cas.Certs) != 2 {
		t.Fatalf("pending server CA: %+v, %v", cas, err)
	}
	next := cas.Certs[1].Sha1Fingerprint
	done(api.Instances.RotateServerCa(project, "ssl", &sqladmin.InstancesRotateServerCaRequest{
		RotateServerCaContext: &sqladmin.RotateServerCaContext{NextVersion: next},
	}).Do())
	active, err := api.Instances.ListServerCas(project, "ssl").Do()
	if err != nil || active.ActiveVersion != next {
		t.Fatalf("active server CA: %+v, %v", active, err)
	}
	db.SetMaxIdleConns(0)
	if err := db.Ping(); err == nil {
		t.Fatal("the previous CA's client certificate still works")
	}
	renewed, err := api.SslCerts.Insert(project, "ssl", &sqladmin.SslCertsInsertRequest{CommonName: "renewed"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	pair, err = tls.X509KeyPair([]byte(renewed.ClientCert.CertInfo.Cert), []byte(renewed.ClientCert.CertPrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	cfg.TLSConfig = cfg.TLSConfig.Clone()
	cfg.TLSConfig.Certificates = []tls.Certificate{pair}
	db2 := stdlib.OpenDB(*cfg)
	defer db2.Close()
	db2.SetMaxIdleConns(0)
	if err := db2.Ping(); err != nil {
		t.Fatal(err)
	}
	fingerprint := renewed.ClientCert.CertInfo.Sha1Fingerprint
	done(api.SslCerts.Delete(project, "ssl", fingerprint).Do())
	if err := db2.Ping(); err == nil {
		t.Fatal("revoked certificate still works")
	}
	if _, err := api.SslCerts.Get(project, "ssl", fingerprint).Do(); err == nil {
		t.Fatal("revoked certificate is still listed")
	}
}

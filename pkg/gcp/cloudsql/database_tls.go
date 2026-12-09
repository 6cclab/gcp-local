package cloudsql

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

func sslMode(sp spec) string {
	mode, _ := path(sp, "settings", "ipConfiguration", "sslMode").(string)
	if mode == "" || mode == "SSL_MODE_UNSPECIFIED" {
		if require, _ := path(sp, "settings", "ipConfiguration", "requireSsl").(bool); require {
			return "ENCRYPTED_ONLY"
		}
	}
	return mode
}

func prepareConnectorCert(sp spec, rn *run, ca *dbserver.CA) error {
	rn.engine = versions[str(sp, "databaseVersion")].engine.name
	rn.connectionName = str(sp, "connectionName")
	rn.dns = connectorDNS(&row{spec: sp})
	cert, err := ca.KeyPair(dbserver.ServerCertificate(str(sp, "project")+":"+str(sp, "name"), rn.dns))
	if err != nil {
		return err
	}
	rn.ca, rn.certificate = ca, cert
	return nil
}

func configureTLS(c *containers.Container, dir string, sp spec, rn *run, ca *dbserver.CA, crl []byte) error {
	if err := prepareConnectorCert(sp, rn, ca); err != nil {
		return err
	}
	serverCert := rn.certificate
	keyPair := ca.KeyPair
	if str(sp, "databaseVersion") == "MYSQL_5_7" {
		// MySQL 5.7's stock OpenSSL configuration negotiates RSA server keys.
		keyPair = func(template *x509.Certificate) (tls.Certificate, error) {
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				return tls.Certificate{}, err
			}
			cert, err := ca.Issue(template, key.Public())
			if err != nil {
				return tls.Certificate{}, err
			}
			return tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}, nil
		}
		var err error
		serverCert, err = keyPair(dbserver.ServerCertificate(str(sp, "project")+":"+str(sp, "name"), rn.dns))
		if err != nil {
			return err
		}
	}
	pair, err := keyPair(clientCertificate("gcp-local database tunnel", ca.Root.NotAfter))
	if err != nil {
		return err
	}

	rn.backendTLS = &tls.Config{RootCAs: ca.Trust(), ServerName: "localhost", MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	if str(sp, "databaseVersion") == "MYSQL_5_7" {
		// The pinned 5.7 image offers DHE or RSA, without ECDHE. Go's
		// default suites omit both, so opt in to AES-GCM with RSA for 5.7.
		rn.backendTLS.CipherSuites = []uint16{tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384}
	}

	configDir := filepath.Join(dir, "tls")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return err
	}
	if err := dbserver.WriteTLSFiles(configDir, ca, serverCert); err != nil {
		return err
	}
	crlFile := filepath.Join(configDir, "client.crl")
	if len(crl) != 0 {
		if err := os.WriteFile(crlFile, crl, 0600); err != nil {
			return err
		}
	} else if err := os.Remove(crlFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	c.Mounts[configDir] = "/cloudsql-tls-setup"
	install := `mkdir -p /cloudsql-tls && cp /cloudsql-tls-setup/* /cloudsql-tls/ && chown -R ENGINE:ENGINE /cloudsql-tls && chmod 600 /cloudsql-tls/* && `
	script := ""
	if len(c.Command) != 0 {
		script = c.Command[2]
	}
	mode := sslMode(sp)
	if rn.engine == "postgres" {
		if script == "" {
			script = "exec docker-entrypoint.sh postgres"
		}
		hba := "local all +cloudsql_iam_users reject\nlocal all all trust\nhostssl all +cloudsql_iam_users all cert map=cloudsql_iam\nhost all +cloudsql_iam_users all reject\n"
		// The fallback TLS certificate is different from the database certificate.
		// Request the password over TLS inside the container for those tunnels,
		// since SCRAM channel binding cannot cross the two TLS sessions.
		hba += "hostssl replication " + adminUser + " all scram-sha-256\n"
		hba += "hostssl all all 127.0.0.1/32 password clientcert=verify-ca\n"
		switch mode {
		case "ENCRYPTED_ONLY":
			hba += "hostssl all all all scram-sha-256\n"
		case "TRUSTED_CLIENT_CERTIFICATE_REQUIRED":
			hba += "hostssl all all all scram-sha-256 clientcert=verify-ca\n"
		default:
			hba += "host all all all scram-sha-256\n"
		}
		if err := os.WriteFile(filepath.Join(configDir, "pg_hba.conf"), []byte(hba), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(configDir, "pg_ident.conf"), []byte("cloudsql_iam /^gcp-local-iam:(.*)$ \\1\n"), 0600); err != nil {
			return err
		}
		script += " -c ssl=on -c ssl_cert_file=/cloudsql-tls/server.crt -c ssl_key_file=/cloudsql-tls/server.key -c ssl_ca_file=/cloudsql-tls/ca.crt -c hba_file=/cloudsql-tls/pg_hba.conf -c ident_file=/cloudsql-tls/pg_ident.conf"
		if len(crl) != 0 {
			script += " -c ssl_crl_file=/cloudsql-tls/client.crl"
		}
	} else {
		if script == "" {
			script = "exec docker-entrypoint.sh mysqld"
		}
		script += " --ssl-ca=/cloudsql-tls/ca.crt --ssl-cert=/cloudsql-tls/server.crt --ssl-key=/cloudsql-tls/server.key"
		if len(crl) != 0 {
			script += " --ssl-crl=/cloudsql-tls/client.crl"
		}
		if mode == "ENCRYPTED_ONLY" || mode == "TRUSTED_CLIENT_CERTIFICATE_REQUIRED" {
			script += " --require-secure-transport=ON"
		}
	}
	c.Command = []string{"sh", "-ec", strings.ReplaceAll(install, "ENGINE", rn.engine) + script}
	return nil
}

type containerDialer interface {
	DialTCP(context.Context, string, string) (net.Conn, error)
}

func (s *Service) backendDial(c containers.Container, addr string) func(context.Context) (net.Conn, error) {
	if c.Unpublished {
		return s.containerDial(c)
	}
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
}

func (s *Service) containerDial(c containers.Container) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		rt, ok := s.opts.Runtime.(containerDialer)
		if !ok {
			return nil, errors.New("container runtime cannot dial unpublished database ports")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return rt.DialTCP(s.ctx, c.Name, c.Port)
	}
}

func certificateIdentity(cert *x509.Certificate) string {
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(loginTokenOID) {
			return string(ext.Value)
		}
	}
	return ""
}

// Remember the last policy applied by gcp-local so ordinary MySQL restarts
// preserve account-level requirements configured by database users.
func applyMySQLCertificatePolicy(ctx context.Context, server interface {
	SetMySQLCertificatePolicy(context.Context, bool) error
}, dir string, require bool) error {
	marker := filepath.Join(dir, "require-mysql-client-certificate")
	if !require {
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err := server.SetMySQLCertificatePolicy(ctx, false); err != nil {
			return err
		}
		return os.Remove(marker)
	}
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		return err
	}
	return server.SetMySQLCertificatePolicy(ctx, true)
}

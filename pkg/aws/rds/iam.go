package rds

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
	"gcp-local/pkg/aws/sigv4"
	"gcp-local/pkg/containers"
)

type databaseCA struct {
	key    *ecdsa.PrivateKey
	root   *x509.Certificate
	trust  *x509.CertPool
	server tls.Certificate
}

func newDatabaseCA() (*databaseCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "aws-local RDS"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, root, root, key.Public(), key)
	if err != nil {
		return nil, err
	}
	root, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	trust := x509.NewCertPool()
	trust.AddCert(root)
	ca := &databaseCA{key: key, root: root, trust: trust}
	ca.server, err = ca.issue("localhost", true)
	return ca, err
}

func (ca *databaseCA) issue(user string, server bool) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	cert := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: user}, NotBefore: ca.root.NotBefore, NotAfter: ca.root.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if server {
		cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		cert.DNSNames = []string{"localhost"}
		cert.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, ca.root, key.Public(), ca.key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func (ca *databaseCA) configure(c *containers.Container, dir string) error {
	path := filepath.Join(dir, "iam")
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	key, err := x509.MarshalPKCS8PrivateKey(ca.server.PrivateKey)
	if err != nil {
		return err
	}
	files := map[string][]byte{
		"ca.crt":      pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.root.Raw}),
		"server.crt":  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.server.Certificate[0]}),
		"server.key":  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
		"pg_hba.conf": []byte("local all all trust\nhostssl all +rds_iam all cert\nhost all +rds_iam all reject\nhost all all all scram-sha-256\n"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(path, name), data, 0o600); err != nil {
			return err
		}
	}
	c.Mounts[path] = "/rds-iam-setup"
	c.Command = []string{"sh", "-ec", `
  install -d -m 700 -o postgres -g postgres /rds-iam
  for file in ca.crt server.crt server.key pg_hba.conf; do
   install -m 600 -o postgres -g postgres "/rds-iam-setup/$file" "/rds-iam/$file"
  done
  exec docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/rds-iam/server.crt -c ssl_key_file=/rds-iam/server.key -c ssl_ca_file=/rds-iam/ca.crt -c hba_file=/rds-iam/pg_hba.conf
 `}
	return nil
}

type iamProxy struct {
	admin    atomic.Pointer[sql.DB]
	listener net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
}

func (p *iamProxy) close() {
	p.cancel()
	_ = p.listener.Close()
	<-p.done
}

func (q session) proxy(r *resource, ca *databaseCA, run *server) (*iamProxy, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(r.Port)))
	if err != nil && r.Port != 0 {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &iamProxy{listener: ln, cancel: cancel, done: make(chan struct{})}
	port := ln.Addr().(*net.TCPAddr).Port
	p.admin.Store(run.db)
	region, account, addr := r.Region, q.account, run.addr
	go func() {
		defer close(p.done)
		var workers sync.WaitGroup
		defer workers.Wait()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
				defer stop()
				verify := func(user, token string) bool { return q.Service.verifyToken(port, region, account, user, token) }
				ca.relay(ctx, conn, addr, p.admin.Load(), verify)
			})
		}
	}()
	return p, nil
}

func (s *Service) verifyToken(port int, region, account, user, token string) bool {
	request, err := http.NewRequest(http.MethodGet, "https://"+token, nil)
	if err != nil || request.URL.User != nil || request.URL.Path != "" && request.URL.Path != "/" || request.URL.Fragment != "" {
		return false
	}
	host, tokenPort, err := net.SplitHostPort(request.Host)
	if err != nil || tokenPort != strconv.Itoa(port) || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
		return false
	}
	query := request.URL.Query()
	if query.Get("Action") != "connect" || query.Get("DBUser") != user {
		return false
	}
	expires, err := strconv.Atoi(query.Get("X-Amz-Expires"))
	if err != nil || expires < 1 || expires > 900 {
		return false
	}
	scope, ok := protocol.SigningScope(request)
	if !ok || scope.Region != region || scope.Service != "rds-db" || scope.AccessKey == "" {
		return false
	}
	credential := sigv4.Credential{Secret: "test"}
	issuerAccount := awslocal.DefaultAccount
	if awslocal.ValidAccount(scope.AccessKey) {
		issuerAccount = scope.AccessKey
	}
	if s.opts.Credentials != nil {
		if issued, ok := s.opts.Credentials.Lookup(scope.AccessKey); ok {
			credential = sigv4.Credential{Secret: issued.Secret, Token: issued.SessionToken, Expires: issued.Expires}
			issuerAccount = issued.Account
		} else if len(scope.AccessKey) == 20 && (strings.HasPrefix(scope.AccessKey, "AKIA") || strings.HasPrefix(scope.AccessKey, "ASIA")) {
			return false
		}
	}
	return issuerAccount == account && sigv4.Verify(request, "rds-db", credential, s.now()) == nil
}

// readPGMessage reads exactly one startup or password packet so the relay
// can hand off the connection without consuming the first application query.
func readPGMessage(r io.Reader) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n < 4 || n > 64*1024 {
		return nil, errors.New("invalid PostgreSQL packet size")
	}
	packet := make([]byte, n)
	copy(packet, size[:])
	_, err := io.ReadFull(r, packet[4:])
	return packet, err
}

func (ca *databaseCA) relay(ctx context.Context, client net.Conn, addr string, db *sql.DB, verify func(string, string) bool) {
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	for {
		startup, err := readPGMessage(client)
		if err != nil || len(startup) < 8 {
			return
		}
		switch binary.BigEndian.Uint32(startup[4:8]) {
		case 80877103: // SSLRequest
			if _, err := client.Write([]byte("S")); err != nil {
				return
			}
			conn := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{ca.server}, MinVersion: tls.VersionTLS12})
			if err := conn.HandshakeContext(ctx); err != nil {
				return
			}
			client = conn
			continue
		case 80877104: // GSSENCRequest
			if _, err := client.Write([]byte("N")); err != nil {
				return
			}
			continue
		case 80877102: // CancelRequest
			ca.forward(ctx, client, addr, startup, "")
			return
		}
		var message pgproto3.StartupMessage
		if err := message.Decode(startup[4:]); err != nil {
			return
		}
		user := message.Parameters["user"]
		var iam bool
		err = db.QueryRowContext(ctx, `WITH RECURSIVE memberships(oid) AS (
   SELECT oid FROM pg_roles WHERE rolname=$1
   UNION
   SELECT m.roleid FROM pg_auth_members m JOIN memberships p ON m.member=p.oid
  ) SELECT EXISTS(SELECT 1 FROM memberships JOIN pg_roles USING (oid) WHERE rolname='rds_iam')`, user).Scan(&iam)
		if err != nil {
			return
		}
		if iam {
			backend := pgproto3.NewBackend(client, client)
			backend.Send(&pgproto3.AuthenticationCleartextPassword{})
			if err := backend.Flush(); err != nil {
				return
			}
			var kind [1]byte
			if _, err := io.ReadFull(client, kind[:]); err != nil || kind[0] != 'p' {
				return
			}
			payload, err := readPGMessage(client)
			if err != nil {
				return
			}
			var password pgproto3.PasswordMessage
			if password.Decode(payload[4:]) != nil || !verify(user, password.Password) {
				backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: fmt.Sprintf("IAM authentication failed for user %q", user)})
				_ = backend.Flush()
				return
			}
		} else {
			user = ""
		}
		ca.forward(ctx, client, addr, startup, user)
		return
	}
}

func (ca *databaseCA) forward(ctx context.Context, client net.Conn, addr string, startup []byte, user string) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if user != "" {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		ssl, _ := (&pgproto3.SSLRequest{}).Encode(nil)
		if _, err := conn.Write(ssl); err != nil {
			return
		}
		var response [1]byte
		if _, err := io.ReadFull(conn, response[:]); err != nil || response[0] != 'S' {
			return
		}
		cert, err := ca.issue(user, false)
		if err != nil {
			return
		}
		backend := tls.Client(conn, &tls.Config{RootCAs: ca.trust, ServerName: "localhost", Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if err := backend.HandshakeContext(ctx); err != nil {
			return
		}
		conn = backend
	}
	if _, err := conn.Write(startup); err != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})
	_ = conn.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() { _, _ = io.Copy(conn, client); _ = conn.Close(); close(done) }()
	_, _ = io.Copy(client, conn)
	_ = client.Close()
	<-done
}

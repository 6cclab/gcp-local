package rds

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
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

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sigv4"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/local"
)

type databaseCA struct {
	*dbserver.CA
	trust  *x509.CertPool
	server tls.Certificate
}

func newDatabaseCA() (*databaseCA, error) {
	ca, err := dbserver.NewCA("aws-local RDS", time.Now())
	if err != nil {
		return nil, err
	}
	server, err := ca.KeyPair(dbserver.ServerCertificate("localhost"))
	return &databaseCA{CA: ca, trust: ca.Trust(), server: server}, err
}

func (ca *databaseCA) issue(user string) (tls.Certificate, error) {
	return ca.KeyPair(&x509.Certificate{Subject: pkix.Name{CommonName: user},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
}

func (ca *databaseCA) configure(c *containers.Container, dir string) error {
	path := filepath.Join(dir, "iam")
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	if err := dbserver.WriteTLSFiles(path, ca.CA, ca.server); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(path, "pg_hba.conf"), []byte("local all all trust\nhostssl all +rds_iam all cert\nhost all +rds_iam all reject\nhost all all all scram-sha-256\n"), 0600); err != nil {
		return err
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
	dbiResource := r.dbResourceID(account)
	resource := func(user string) string {
		return "arn:aws:rds-db:" + region + ":" + account + ":dbuser:" + dbiResource + "/" + user
	}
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
				verify := func(user, token string) bool {
					key, ok := q.Service.verifyToken(port, region, account, user, token)
					return ok && q.Service.authorizeConnect(ctx, key, resource(user))
				}
				ca.relay(ctx, conn, addr, p.admin.Load(), verify)
			})
		}
	}()
	return p, nil
}

// ConnectAuthorizer decides whether the principal behind accessKey may connect
// to a database as the user that resource (an rds-db dbuser ARN) names.
type ConnectAuthorizer func(ctx context.Context, accessKey, resource string) error

// SetConnectAuthorizer makes IAM database authentication check rds-db:connect.
// Without one, a valid token is enough.
func (s *Service) SetConnectAuthorizer(authorize ConnectAuthorizer) {
	s.connect.Store(&authorize)
}

func (s *Service) authorizeConnect(ctx context.Context, accessKey, resource string) bool {
	authorize := s.connect.Load()
	return authorize == nil || (*authorize)(ctx, accessKey, resource) == nil
}

// dbResourceID is the id in the dbuser ARNs of rds-db:connect: DbiResourceId
// for an instance, DbClusterResourceId for a cluster.
func (r *resource) dbResourceID(account string) string {
	if r.Kind == "cluster" {
		return "cluster-" + local.StateKey(r.arn(account))
	}
	return "db-" + local.StateKey(r.arn(account))
}

// verifyToken checks the signed connect URL a client sends as its password and
// returns the access key that signed it.
func (s *Service) verifyToken(port int, region, account, user, token string) (accessKey string, ok bool) {
	request, err := http.NewRequest(http.MethodGet, "https://"+token, nil)
	if err != nil || request.URL.User != nil || request.URL.Path != "" && request.URL.Path != "/" || request.URL.Fragment != "" {
		return "", false
	}
	host, tokenPort, err := net.SplitHostPort(request.Host)
	if err != nil || tokenPort != strconv.Itoa(port) || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
		return "", false
	}
	query := request.URL.Query()
	if query.Get("Action") != "connect" || query.Get("DBUser") != user {
		return "", false
	}
	expires, err := strconv.Atoi(query.Get("X-Amz-Expires"))
	if err != nil || expires < 1 || expires > 900 {
		return "", false
	}
	scope, ok := protocol.SigningScope(request)
	if !ok || scope.Region != region || scope.Service != "rds-db" || scope.AccessKey == "" {
		return "", false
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
			return "", false
		}
	}
	return scope.AccessKey, issuerAccount == account && sigv4.Verify(request, "rds-db", credential, s.now()) == nil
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
		cert, err := ca.issue(user)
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

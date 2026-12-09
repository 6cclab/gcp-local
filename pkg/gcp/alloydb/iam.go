package alloydb

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
)

const iamRoleComment = "gcp-local:alloydb-iam"

var iamUsername = regexp.MustCompile(`^[A-Za-z0-9_.+-]+@[A-Za-z0-9.-]+$`)

func loadIAMKey(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "alloydb-iam-key")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		key, err := os.ReadFile(path)
		if err == nil && len(key) == 0 {
			return "", errors.New("the AlloyDB IAM key is empty")
		}
		return string(key), err
	}
	if err != nil {
		return "", err
	}
	key := randomID()
	_, err = f.WriteString(key)
	return key, errors.Join(err, f.Close())
}

func (s *Service) iamPassword(user string) string {
	return postgres.IAMPassword(s.iamKey, "alloydb-iam", user)
}

func (s *Service) iamLogin(user, member, resource string) bool {
	kind, email, ok := strings.Cut(member, ":")
	if !ok || (kind != "user" && kind != "serviceAccount") {
		return false
	}
	match := strings.EqualFold(user, email)
	if kind == "serviceAccount" {
		match = match || strings.EqualFold(user, strings.TrimSuffix(email, ".gserviceaccount.com"))
	}
	return match && (s.opts.Allowed == nil || s.opts.Allowed(member, "alloydb.users.login", resource))
}

func (s *Service) relayClient(ctx context.Context, client net.Conn, addr string, n clusterName, resource, member string) {
	_ = client.SetDeadline(time.Now().Add(15 * time.Second))
	var startup []byte
	var message pgproto3.StartupMessage
	for {
		var err error
		startup, err = postgres.Startup(client)
		if err != nil {
			return
		}
		code := binary.BigEndian.Uint32(startup[4:8])
		if code == postgres.SSLRequestCode || code == postgres.GSSRequestCode {
			if _, err := client.Write([]byte("N")); err != nil {
				return
			}
			continue
		}
		if code != postgres.CancelRequestCode && message.Decode(startup[4:]) != nil {
			return
		}
		break
	}
	user := message.Parameters["user"]
	if user != "" && s.isIAM(ctx, n, user) {
		s.relayIAM(ctx, client, addr, user, resource, member, message.Parameters)
		return
	}
	dialer := net.Dialer{Timeout: 15 * time.Second}
	backend, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return
	}
	defer backend.Close()
	if _, err := backend.Write(startup); err == nil {
		dbserver.Relay(client, backend)
	}
}

func (s *Service) isIAM(ctx context.Context, n clusterName, user string) bool {
	pg, err := s.server(ctx, n)
	if err != nil {
		return false
	}
	server, ok := pg.(*pgServer)
	if !ok {
		return false
	}
	var iam bool
	err = server.db.QueryRowContext(ctx, `SELECT coalesce(shobj_description(oid, 'pg_authid') = $2, false) FROM pg_roles WHERE rolname = $1`, user, iamRoleComment).Scan(&iam)
	return err == nil && iam
}

func (s *Service) relayIAM(ctx context.Context, client net.Conn, addr, user, resource, member string, params map[string]string) {
	front := pgproto3.NewBackend(client, client)
	reject := func() {
		front.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: "AlloyDB IAM authentication failed"})
		_ = front.Flush()
	}
	if member == "" {
		token, ok := postgres.RequestToken(front)
		if !ok {
			return
		}
		p, err := s.opts.Tokens.Resolve(token)
		if err != nil {
			reject()
			return
		}
		member = p.Member
	}
	if !s.iamLogin(user, member, resource) {
		reject()
		return
	}
	cfg, err := pgconn.ParseConfig("sslmode=disable")
	if err != nil {
		reject()
		return
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		reject()
		return
	}
	portNum, _ := strconv.ParseUint(port, 10, 16)
	cfg.Host, cfg.Port, cfg.User, cfg.Password = host, uint16(portNum), user, s.iamPassword(user)
	cfg.Database = params["database"]
	cfg.RuntimeParams = make(map[string]string)
	for key, val := range params {
		if key != "user" && key != "database" {
			cfg.RuntimeParams[key] = val
		}
	}
	timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	backend, err := pgconn.ConnectConfig(timeout, cfg)
	if err != nil {
		reject()
		return
	}
	defer backend.Close(ctx)
	if err := backend.SyncConn(timeout); err != nil {
		reject()
		return
	}
	hijacked, err := backend.Hijack()
	if err != nil {
		reject()
		return
	}
	defer hijacked.Conn.Close()
	front.Send(&pgproto3.AuthenticationOk{})
	for _, key := range []string{"server_version", "server_encoding", "client_encoding", "application_name", "DateStyle", "TimeZone", "standard_conforming_strings", "integer_datetimes", "IntervalStyle", "is_superuser", "session_authorization", "default_transaction_read_only", "in_hot_standby"} {
		if value, ok := hijacked.ParameterStatuses[key]; ok {
			front.Send(&pgproto3.ParameterStatus{Name: key, Value: value})
		}
	}
	front.Send(&pgproto3.BackendKeyData{ProcessID: hijacked.PID, SecretKey: hijacked.SecretKey})
	front.Send(&pgproto3.ReadyForQuery{TxStatus: hijacked.TxStatus})
	if front.Flush() == nil {
		dbserver.Relay(client, hijacked.Conn)
	}
}

func (s *Service) listenDatabase(ctx context.Context, n clusterName, name, address, backend string) (string, error) {
	if address == "" {
		address = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
	}
	s.wg.Go(func() {
		stop := context.AfterFunc(ctx, func() { listener.Close() })
		defer stop()
		defer listener.Close()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.wg.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { conn.Close() })
				defer stop()
				s.relayClient(ctx, conn, backend, n, name, "")
			})
		}
	})
	return listener.Addr().String(), nil
}

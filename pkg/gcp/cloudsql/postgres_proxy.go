package cloudsql

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
	"io"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

func (s *Service) relayDatabase(client, backend net.Conn, route connectorRoute, peer *x509.Certificate) {
	switch route.run.engine {
	case "mysql":
		s.relayMySQL(client, backend, route, certificateIdentity(peer))
	case "postgres":
		s.relayPostgres(client, backend, route, certificateIdentity(peer))
	case "sqlserver":
		dbserver.Relay(client, backend)
	}
}

func (s *Service) relayPostgres(client, raw net.Conn, route connectorRoute, member string) {
	var startup []byte
	var message pgproto3.StartupMessage
	for {
		var err error
		startup, err = postgres.Startup(client)
		if err != nil {
			return
		}
		switch binary.BigEndian.Uint32(startup[4:8]) {
		case postgres.SSLRequestCode:
			if _, err := client.Write([]byte("S")); err != nil {
				return
			}
			conn := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{route.run.certificate}, MinVersion: tls.VersionTLS12})
			if conn.HandshakeContext(s.ctx) != nil {
				return
			}
			client = conn
			continue
		case postgres.GSSRequestCode:
			if _, err := client.Write([]byte("N")); err != nil {
				return
			}
			continue
		case postgres.CancelRequestCode:
			// Cancellation uses the backend's connection ID and secret.
		default:
			if message.Decode(startup[4:]) != nil {
				return
			}
		}
		break
	}
	config := route.run.backendTLS
	user := User{Name: message.Parameters["user"]}
	if user.Name != "" {
		typ := s.userType(route.project, route.instance, user)
		if typ != builtin {
			front := pgproto3.NewBackend(client, client)
			token := ""
			if member == "" {
				var ok bool
				token, ok = postgres.RequestToken(front)
				if !ok {
					return
				}
			}
			if !s.iamLogin(route, user, typ, member, token) {
				front.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: "Cloud SQL IAM authentication failed"})
				_ = front.Flush()
				return
			}
			cert, err := route.run.ca.KeyPair(clientCertificate("gcp-local-iam:"+user.Name, s.opts.Now().Add(time.Minute)))
			if err != nil {
				return
			}
			config = config.Clone()
			config.Certificates = []tls.Certificate{cert}
		}
	}
	ssl, _ := (&pgproto3.SSLRequest{}).Encode(nil)
	if _, err := raw.Write(ssl); err != nil {
		return
	}
	var response [1]byte
	if _, err := io.ReadFull(raw, response[:]); err != nil || response[0] != 'S' {
		return
	}
	backend := tls.Client(raw, config)
	if backend.HandshakeContext(s.ctx) != nil {
		return
	}
	if _, err := backend.Write(startup); err != nil {
		return
	}
	dbserver.Relay(client, backend)
}

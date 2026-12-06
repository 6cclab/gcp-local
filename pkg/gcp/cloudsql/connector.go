package cloudsql

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"gcp-local/pkg/containers/dbserver"
	"gcp-local/pkg/local"
)

// ListenConnectors serves the TLS tunnel used by Cloud SQL connectors.
func (s *Service) ListenConnectors(addr string) (net.Addr, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	ca, err := s.connectorFallbackCA()
	if err != nil {
		listener.Close()
		return nil, err
	}
	s.mu.Lock()
	if s.ctx.Err() != nil || s.fallbackCA != nil {
		s.mu.Unlock()
		listener.Close()
		return nil, errors.New("Cloud SQL connector listener already started or service closed")
	}
	s.fallbackCA = ca
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		stop := context.AfterFunc(s.ctx, func() { listener.Close() })
		defer stop()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer conn.Close()
				stop := context.AfterFunc(s.ctx, func() { conn.Close() })
				defer stop()
				s.relayConnector(conn)
			}()
		}
	}()
	return listener.Addr(), nil
}

type connectorRoute struct {
	run               *run
	project, instance string
	names             []string
}

func (s *Service) routes() []connectorRoute {
	s.mu.Lock()
	defer s.mu.Unlock()
	var routes []connectorRoute
	for k, rn := range s.runs {
		if rn.isReady() && rn.ca != nil {
			project, name, _ := strings.Cut(k, "/")
			routes = append(routes, connectorRoute{rn, project, name, []string{rn.dns, rn.connectionName, project + ":" + name}})
		}
	}
	return routes
}

func routeByName(routes []connectorRoute, name string) *connectorRoute {
	for i, route := range routes {
		for _, candidate := range route.names {
			if strings.EqualFold(candidate, name) {
				return &routes[i]
			}
		}
	}
	return nil
}

func routeByCertificate(routes []connectorRoute, cert *x509.Certificate, now time.Time) *connectorRoute {
	for i, route := range routes {
		if routeCertificate(cert, route.run.ca, now) {
			return &routes[i]
		}
	}
	return nil
}

func (s *Service) relayConnector(raw net.Conn) {
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	var target *connectorRoute
	var fallback bool
	config := &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		routes := s.routes()
		if hello.ServerName != "" {
			target = routeByName(routes, hello.ServerName)
			if target == nil {
				return nil, errors.New("unknown Cloud SQL server name")
			}
			cfg := connectorTLS(target.run.certificate, target.run.ca)
			cfg.Time = s.opts.Now
			return cfg, nil
		}
		roots := x509.NewCertPool()
		for _, route := range routes {
			roots.AddCert(route.run.ca.Root)
		}
		if len(routes) == 0 {
			return nil, errors.New("no Cloud SQL instances are running")
		}
		pair := routes[0].run.certificate
		if len(routes) > 1 {
			fallback = true
			var err error
			pair, err = s.fallbackCertificate(routes)
			if err != nil {
				return nil, err
			}
		}
		return &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
			MinVersion: tls.VersionTLS12, Time: s.opts.Now, VerifyConnection: func(state tls.ConnectionState) error {
				target = routeByCertificate(routes, state.PeerCertificates[0], s.opts.Now())
				if target == nil {
					return errors.New("unknown Cloud SQL client certificate issuer")
				}
				return nil
			}}, nil
	}}
	client := tls.Server(raw, config)
	if err := client.HandshakeContext(s.ctx); err != nil {
		return
	}
	peer := client.ConnectionState().PeerCertificates[0]
	if peer.Subject.CommonName != target.run.connectionName || !isConnectorCertificate(peer) {
		return
	}
	dial := target.run.dial
	if fallback && target.run.engine == "postgres" {
		dial = target.run.localDial
	}
	backend, err := dial(s.ctx)
	if err != nil {
		return
	}
	defer backend.Close()
	stop := context.AfterFunc(s.ctx, func() { backend.Close() })
	defer stop()
	_ = backend.SetDeadline(time.Now().Add(15 * time.Second))
	s.relayDatabase(client, backend, *target, peer)
}

func relay(client, backend net.Conn) {
	_ = client.SetDeadline(time.Time{})
	_ = backend.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(backend, client)
		backend.Close()
		close(done)
	}()
	_, _ = io.Copy(client, backend)
	client.Close()
	<-done
}

func isConnectorCertificate(cert *x509.Certificate) bool {
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(connectorCertOID) {
			return true
		}
	}
	return false
}

// The TLS server presents its certificate before it sees the client
// certificate. Clients without SNI trust this stack-wide server CA and can
// verify their instance's DNS name against the fallback certificate's SANs.
func (s *Service) fallbackCertificate(routes []connectorRoute) (tls.Certificate, error) {
	dns := make([]string, 0, len(routes))
	for _, route := range routes {
		dns = append(dns, route.run.dns)
	}
	slices.Sort(dns)
	names := strings.Join(dns, ",")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fallbackNames == names {
		return s.fallbackPair, nil
	}
	cert, err := s.fallbackCA.KeyPair(dbserver.ServerCertificate("gcp-local Cloud SQL", dns...))
	if err != nil {
		return tls.Certificate{}, err
	}
	s.fallbackNames, s.fallbackPair = names, cert
	return cert, nil
}

func (s *Service) connectorFallbackCA() (*dbserver.CA, error) {
	db, err := local.OpenDB(s.stateDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := local.Migrate(db, "cloudsql_connector", []string{`CREATE TABLE sql_connector_ca (
  id INTEGER PRIMARY KEY CHECK(id=1), cert BLOB NOT NULL, key BLOB NOT NULL
 )`}); err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var cert, key []byte
	err = tx.QueryRow("SELECT cert,key FROM sql_connector_ca WHERE id=1").Scan(&cert, &key)
	if err == nil {
		return decodeCA(cert, key)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	ca, err := dbserver.NewCA("gcp-local Cloud SQL connector CA", s.opts.Now())
	if err != nil {
		return nil, err
	}
	key, err = x509.MarshalPKCS8PrivateKey(ca.Key)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec("INSERT INTO sql_connector_ca VALUES (1,?,?)", ca.Root.Raw, key); err != nil {
		return nil, err
	}
	return ca, tx.Commit()
}

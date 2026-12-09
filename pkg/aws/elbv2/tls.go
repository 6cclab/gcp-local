package elbv2

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func secure(protocol string) bool { return protocol == "HTTPS" || protocol == "TLS" }

// tlsPolicy maps policy names to protocol floors and pre-TLS 1.3 cipher suites.
func tlsPolicy(policy string) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS10}
	switch {
	case strings.Contains(policy, "TLS13-1-3"):
		cfg.MinVersion = tls.VersionTLS13
	case strings.Contains(policy, "TLS13-1-2"), strings.Contains(policy, "TLS-1-2"), strings.Contains(policy, "TLS12"), strings.Contains(policy, "FS-1-2"):
		cfg.MinVersion = tls.VersionTLS12
	case strings.Contains(policy, "TLS13-1-1"), strings.Contains(policy, "TLS-1-1"):
		cfg.MinVersion = tls.VersionTLS11
	}
	cfg.CipherSuites = []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	}
	if !strings.Contains(policy, "Res") && !strings.Contains(policy, "FIPS") {
		cfg.CipherSuites = append(cfg.CipherSuites, tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA)
	}
	if !strings.Contains(policy, "FS") && !strings.Contains(policy, "TLS13") {
		cfg.CipherSuites = append(cfg.CipherSuites, tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_128_CBC_SHA)
	}
	return cfg
}

func chooseCertificate(hello *tls.ClientHelloInfo, fallback *tls.Certificate, choices []*tls.Certificate) *tls.Certificate {
	var firstMatch *tls.Certificate
	if hello.ServerName != "" {
		for _, cert := range choices {
			if cert.Leaf == nil || hello.SupportsCertificate(cert) != nil {
				continue
			}
			if slices.ContainsFunc(cert.Leaf.DNSNames, func(name string) bool { return strings.EqualFold(name, hello.ServerName) }) {
				return cert
			}
			if firstMatch == nil {
				firstMatch = cert
			}
		}
	}
	if firstMatch != nil {
		return firstMatch
	}
	return fallback
}

func certificateARNs(listener *resource) []string {
	var arns []string
	for _, raw := range listener.Data.list("Certificates") {
		if cert, ok := raw.(map[string]any); ok {
			arns = append(arns, fields(cert).str("CertificateArn"))
		}
	}
	return append(arns, slices.Sorted(maps.Keys(listener.Data.obj("ExtraCertificates")))...)
}

// LockCertificateUsers protects a certificate's listener references until unlock.
func (s *Service) LockCertificateUsers(ctx context.Context, arn string) ([]string, func()) {
	s.mu.Lock()
	return s.certificateUsers(ctx, arn), s.mu.Unlock
}

func (s *Service) certificateUsers(ctx context.Context, arn string) []string {
	if s.closed {
		return nil
	}
	caller := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return nil
	}
	items, err := load(ctx, db, caller.Region)
	if err != nil {
		return nil
	}
	var users []string
	for _, listener := range items.sorted("Listener") {
		if secure(listener.Data.str("Protocol")) && slices.Contains(certificateARNs(listener), arn) {
			users = append(users, listener.Parent)
		}
	}
	slices.Sort(users)
	return slices.Compact(users)
}

func (s *Service) listenerTLS(l *socket) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS10, Time: s.now, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		items, err := s.snapshot(hello.Context(), l)
		if err != nil {
			return nil, err
		}
		listener := items[l.arn]
		arns := certificateARNs(listener)
		if s.opts.Certificate == nil || len(arns) == 0 {
			return nil, fmt.Errorf("listener %s has no TLS certificate", l.arn)
		}
		caller := protocol.Caller{Account: l.account, Region: l.region}
		cert, err := s.opts.Certificate(caller, arns[0])
		if err != nil {
			return nil, err
		}
		choices := []*tls.Certificate{cert}
		names := []string{arns[0]}
		for _, arn := range arns[1:] {
			if extra, err := s.opts.Certificate(caller, arn); err == nil {
				choices = append(choices, extra)
				names = append(names, arn)
			}
		}
		cfg := tlsPolicy(listener.Data.str("SslPolicy"))
		cfg.Time = s.now
		chosen := chooseCertificate(hello, cert, choices)
		cfg.Certificates = []tls.Certificate{*chosen}
		if conn, ok := hello.Conn.(*listenerConn); ok {
			conn.certificate = names[slices.Index(choices, chosen)]
			if chosen.Leaf.VerifyHostname(hello.ServerName) == nil {
				conn.serverName = hello.ServerName
			}
		}
		mutual := listener.Data.obj("MutualAuthentication")
		if mutual.str("Mode") == "verify" {
			store := items[mutual.str("TrustStoreArn")]
			pool := x509.NewCertPool()
			if store == nil || !pool.AppendCertsFromPEM([]byte(store.Data.str("CABundle"))) {
				return nil, fmt.Errorf("listener %s has no usable trust store", l.arn)
			}
			cfg.ClientAuth, cfg.ClientCAs, cfg.Time = tls.RequireAndVerifyClientCert, pool, s.now
		}
		return cfg, nil
	}}
}

type tlsSocketListener struct {
	net.Listener
	secure *atomic.Bool
	config *tls.Config
}

func (l *tlsSocketListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil && l.secure.Load() {
		conn = tls.Server(&listenerConn{Conn: conn, trace: id()}, l.config)
	}
	return conn, err
}

type listenerConn struct {
	net.Conn
	certificate, serverName, trace string
}

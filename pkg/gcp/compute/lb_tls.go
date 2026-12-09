package compute

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	vmbox "github.com/6cclab/stackyard/pkg/containers/vm"
	"github.com/6cclab/stackyard/pkg/seal"
	"google.golang.org/protobuf/proto"
)

func (s *Service) tlsConfig(rule ref) *tls.Config {
	return &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		r, err := s.rules.get(rule.Project, rule.region(), rule.Name)
		if err != nil {
			return nil, err
		}
		target, _ := parseRef(r.GetTarget())
		var proxy *computepb.TargetHttpsProxy
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if target.Collection == "targetSslProxies" {
			p, err := s.sslProxies.get(target.Project, target.region(), target.Name)
			if err != nil {
				return nil, err
			}
			proxy = &computepb.TargetHttpsProxy{SslCertificates: p.SslCertificates, SslPolicy: p.SslPolicy, CertificateMap: p.CertificateMap}
		} else {
			proxy, err = s.tlsProxies.get(target.Project, target.region(), target.Name)
			if err != nil {
				return nil, err
			}
			cfg.NextProtos = []string{"h2", "http/1.1"}
		}
		if policy, ok := parseRef(proxy.GetSslPolicy()); ok {
			p, err := s.sslPolicies.get(policy.Project, policy.region(), policy.Name)
			if err != nil {
				return nil, err
			}
			cfg.MinVersion = map[string]uint16{"TLS_1_0": tls.VersionTLS10, "TLS_1_1": tls.VersionTLS11, "TLS_1_2": tls.VersionTLS12, "TLS_1_3": tls.VersionTLS13}[p.GetMinTlsVersion()]
			for _, suite := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
				for _, feature := range p.EnabledFeatures {
					if suite.Name == feature || suite.Name == strings.TrimSuffix(feature, "_SHA256") && strings.Contains(feature, "CHACHA20") {
						cfg.CipherSuites = append(cfg.CipherSuites, suite.ID)
					}
				}
			}
		}
		certs, err := s.proxyCertificates(proxy, hello.ServerName)
		if err != nil {
			return nil, err
		}
		cfg.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			var fallback *tls.Certificate
			for _, cert := range certs {
				// SupportsCertificate also checks the name. Check cryptographic compatibility separately.
				client := *hello
				client.ServerName = ""
				if client.SupportsCertificate(cert) != nil {
					continue
				}
				if fallback == nil {
					fallback = cert
				}
				if cert.Leaf.VerifyHostname(hello.ServerName) == nil {
					return cert, nil
				}
			}
			if fallback == nil {
				return nil, fmt.Errorf("no compatible certificate for %q", hello.ServerName)
			}
			return fallback, nil
		}
		return cfg, nil
	}}
}

func (s *Service) proxyCertificates(p *computepb.TargetHttpsProxy, host string) ([]*tls.Certificate, error) {
	var out []*tls.Certificate
	if p.GetCertificateMap() != "" && s.opts.CertificateMap != nil {
		materials, err := s.opts.CertificateMap(p.GetCertificateMap(), host)
		if err != nil {
			return nil, err
		}
		for _, material := range materials {
			if material.Certificate != nil {
				out = append(out, material.Certificate)
				continue
			}
			cert, err := s.managedCertificate(material.Domains)
			if err != nil {
				return nil, err
			}
			out = append(out, cert)
		}
		return out, nil
	}
	for _, link := range p.GetSslCertificates() {
		ref, ok := parseRef(link)
		if !ok {
			continue
		}
		c, err := s.certs.get(ref.Project, ref.region(), ref.Name)
		if err != nil {
			return nil, err
		}
		if c.Managed != nil {
			cert, err := s.managedCertificate(c.Managed.Domains)
			if err != nil {
				return nil, err
			}
			out = append(out, cert)
			continue
		}
		key, err := s.computeCertificateKey(c)
		if err != nil {
			continue
		}
		cert, err := tls.X509KeyPair([]byte(c.GetCertificate()), key)
		if err == nil {
			out = append(out, &cert)
		}
	}
	return out, nil
}

func (s *Service) managedCertificate(names []string) (*tls.Certificate, error) {
	s.certMu.Lock()
	defer s.certMu.Unlock()
	cacheKey := strings.Join(names, "\x00")
	now := s.opts.Now()
	if cert := s.managedCerts[cacheKey]; cert != nil && now.Before(cert.Leaf.NotAfter.Add(-time.Hour)) {
		return cert, nil
	}
	ca, err := s.localCA(now)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	var domains []string
	for _, name := range names {
		domains = append(domains, name)
		if !strings.HasSuffix(name, ".localhost") {
			domains = append(domains, name+".localhost")
		}
	}
	leaf := &x509.Certificate{
		DNSNames: domains, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(30 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := issueCertificate(leaf, ca.Leaf, &key.PublicKey, ca.PrivateKey)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	cert := &tls.Certificate{Certificate: [][]byte{der, ca.Certificate[0]}, Leaf: parsed, PrivateKey: key}
	s.managedCerts[cacheKey] = cert
	return cert, nil
}

func issueCertificate(template, parent *x509.Certificate, public, private any) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	template.SerialNumber = serial
	return x509.CreateCertificate(rand.Reader, template, parent, public, private)
}

// localCA is called with certMu held.
func (s *Service) localCA(now time.Time) (*tls.Certificate, error) {
	keyPath := filepath.Join(s.stateDir, "lb-ca-key.pem")
	certPath := filepath.Join(s.stateDir, "lb-ca.pem")
	keyPEM, err := os.ReadFile(keyPath)
	if os.IsNotExist(err) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return nil, err
		}
		keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
		if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	certPEM, err := os.ReadFile(certPath)
	if os.IsNotExist(err) {
		block, _ := pem.Decode(keyPEM)
		if block == nil {
			return nil, fmt.Errorf("invalid load balancer CA key")
		}
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		root := &x509.Certificate{
			NotBefore: now.Add(-24 * time.Hour), NotAfter: now.AddDate(10, 0, 0),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		root.Subject.CommonName = "gcp-local Load Balancer CA"
		der, err := issueCertificate(root, root, &key.PublicKey, key)
		if err != nil {
			return nil, err
		}
		certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		if err := os.WriteFile(certPath, certPEM, 0644); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	return &cert, err
}

func (s *Service) sealComputeCertificate(c *computepb.SslCertificate) (*computepb.SslCertificate, error) {
	sealer, err := seal.FromFile(filepath.Join(s.stateDir, "lb-certificates.key"))
	if err != nil {
		return nil, err
	}
	stored := proto.CloneOf(c)
	stored.PrivateKey = proto.String(base64.StdEncoding.EncodeToString(sealer.Seal([]byte(c.GetPrivateKey()), c.GetSelfLink())))
	return stored, nil
}

func (s *Service) computeCertificateKey(c *computepb.SslCertificate) ([]byte, error) {
	encrypted, err := base64.StdEncoding.DecodeString(c.GetPrivateKey())
	if err != nil || len(encrypted) == 0 {
		return nil, fmt.Errorf("no stored private key for %s", c.GetName())
	}
	sealer, err := seal.FromFile(filepath.Join(s.stateDir, "lb-certificates.key"))
	if err != nil {
		return nil, err
	}
	return sealer.Open(encrypted, c.GetSelfLink())
}

func (s *Service) redirectHTTPSPort(source *listener, host string) string {
	if host != "localhost" && host != localIP && host != vmbox.GuestHost && !strings.HasSuffix(host, ".localhost") {
		return ""
	}
	sourceRef, _ := parseRef(source.rule)
	s.lbMu.Lock()
	var targets []*listener
	for _, listener := range s.listeners {
		r, _ := parseRef(listener.rule)
		if listener.https && listener.project == source.project && r.Scope == sourceRef.Scope && listener.internal == source.internal {
			targets = append(targets, listener)
		}
	}
	s.lbMu.Unlock()
	if len(targets) == 1 {
		return strconv.Itoa(targets[0].port)
	}
	match := ""
	for _, target := range targets {
		r, _ := parseRef(target.rule)
		rule, err := s.rules.get(r.Project, r.region(), r.Name)
		if err != nil {
			continue
		}
		proxy, _ := parseRef(rule.GetTarget())
		p, err := s.tlsProxies.get(proxy.Project, proxy.region(), proxy.Name)
		if err != nil {
			continue
		}
		m, _ := parseRef(p.GetUrlMap())
		urlMap, err := s.urlMaps.get(m.Project, m.region(), m.Name)
		if err == nil && matcherFor(urlMap, host) != nil {
			if match != "" {
				return ""
			}
			match = strconv.Itoa(target.port)
		}
	}
	return match
}

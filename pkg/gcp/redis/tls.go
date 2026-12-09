package redis

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
)

func usesTLS(inst *redispb.Instance) bool {
	return inst.TransitEncryptionMode == redispb.Instance_SERVER_AUTHENTICATION
}

func (s *Service) client(inst *redispb.Instance) Client {
	if !usesTLS(inst) {
		return s.opts.Client
	}
	if _, ok := s.opts.Client.(RESP); !ok {
		return s.opts.Client
	}
	roots := x509.NewCertPool()
	for _, ca := range inst.ServerCaCerts {
		roots.AppendCertsFromPEM([]byte(ca.Cert))
	}
	return RESP{TLSConfig: &tls.Config{RootCAs: roots, ServerName: containers.HostName, MinVersion: tls.VersionTLS12, Time: s.opts.Now}}
}

func (s *Service) configureTLS(n instanceName, inst *redispb.Instance) error {
	if !usesTLS(inst) || len(inst.ServerCaCerts) != 0 {
		return nil
	}
	dir := filepath.Join(s.dataDir(n), "tls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := s.opts.Now().UTC()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: n.String()},
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(10, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	server := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: containers.HostName},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:    []string{containers.HostName, "localhost", "host.docker.internal"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	for i := 0; i <= 5; i++ {
		server.DNSNames = append(server.DNSNames, s.nodeName(n, fmt.Sprintf("node-%d", i)))
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, server, ca, &serverKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	key, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		return err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	for name, value := range map[string][]byte{
		"ca.pem":     caPEM,
		"server.pem": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		"server.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), value, 0o600); err != nil {
			return err
		}
	}
	fingerprint := sha1.Sum(caDER)
	inst.ServerCaCerts = []*redispb.TlsCertificate{{
		Cert: string(caPEM), SerialNumber: ca.SerialNumber.String(), CreateTime: timestamppb.New(now),
		ExpireTime: timestamppb.New(ca.NotAfter), Sha1Fingerprint: hex.EncodeToString(fingerprint[:]),
	}}
	return nil
}

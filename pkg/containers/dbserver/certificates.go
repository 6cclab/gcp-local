package dbserver

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CA signs a database's server and client certificates.
type CA struct {
	Root *x509.Certificate
	Key  crypto.Signer
}

func NewCA(name string, now time.Time) (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-time.Minute),
		NotAfter: now.AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	root, err := sign(template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return &CA{Root: root, Key: key}, nil
}

func sign(template, parent *x509.Certificate, publicKey crypto.PublicKey, signer crypto.Signer) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	template.SerialNumber = serial
	der, err := x509.CreateCertificate(rand.Reader, template, parent, publicKey, signer)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

func (ca *CA) Issue(template *x509.Certificate, key crypto.PublicKey) (*x509.Certificate, error) {
	template.NotBefore = ca.Root.NotBefore
	if template.NotAfter.IsZero() || template.NotAfter.After(ca.Root.NotAfter) {
		template.NotAfter = ca.Root.NotAfter
	}
	template.KeyUsage = x509.KeyUsageDigitalSignature
	return sign(template, ca.Root, key, ca.Key)
}

func (ca *CA) KeyPair(template *x509.Certificate) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := ca.Issue(template, key.Public())
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}, nil
}

func (ca *CA) Trust() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.Root)
	return p
}

func ServerCertificate(name string, dns ...string) *x509.Certificate {
	return &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, DNSNames: append([]string{"localhost"}, dns...),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
}

func CertPEM(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// WriteTLSFiles writes the credentials that database images load at startup.
func WriteTLSFiles(path string, ca *CA, server tls.Certificate) error {
	key, err := x509.MarshalPKCS8PrivateKey(server.PrivateKey)
	if err != nil {
		return err
	}
	files := map[string][]byte{
		"ca.crt": []byte(CertPEM(ca.Root.Raw)), "server.crt": []byte(CertPEM(server.Certificate[0])),
		"server.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(path, name), data, 0600); err != nil {
			return err
		}
	}
	return nil
}

func DecodeCA(der, key []byte) (*CA, error) {
	root, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	signer, ok := parsed.(crypto.Signer)
	if !ok {
		return nil, errors.New("invalid database CA key")
	}
	return &CA{Root: root, Key: signer}, nil
}

func ParsePublicKey(value string) (crypto.PublicKey, error) {
	block, rest := pem.Decode([]byte(value))
	if block != nil && len(strings.TrimSpace(string(rest))) == 0 {
		switch block.Type {
		case "PUBLIC KEY", "RSA PUBLIC KEY":
			if key, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
				return key, nil
			}
			if key, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
				return key, nil
			}
		}
	}
	return nil, errors.New("provide a PEM-encoded public key")
}

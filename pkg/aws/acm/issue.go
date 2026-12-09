package acm

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var domainPattern = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (s *Service) request(db *sql.DB, c protocol.Caller, in *input) (output, error) {
	if in.ValidationMethod != "DNS" && in.ValidationMethod != "EMAIL" {
		return nil, fault("ValidationException", "Specify DNS or EMAIL validation.")
	}
	if in.KeyAlgorithm != "" && in.KeyAlgorithm != "RSA-2048" && in.KeyAlgorithm != "EC_prime256v1" && in.KeyAlgorithm != "EC_secp384r1" {
		return nil, fault("InvalidArgsException", "Unsupported key algorithm %s.", in.KeyAlgorithm)
	}
	if in.IdempotencyToken != "" {
		records, err := all(db, c.Region)
		if err != nil {
			return nil, err
		}
		for _, r := range records {
			if r.Token == in.IdempotencyToken && s.now().Before(r.Created.Add(time.Hour)) {
				return output{"CertificateArn": r.ARN}, nil
			}
		}
	}
	r, err := s.newRecord(c, in)
	if err != nil {
		return nil, err
	}
	r.Method, r.Token = in.ValidationMethod, in.IdempotencyToken
	r.KeyAlgorithm = in.KeyAlgorithm
	for _, name := range append([]string{in.DomainName}, in.SubjectAlternativeNames...) {
		name = strings.ToLower(strings.TrimSuffix(name, "."))
		if len(name) > 253 || !domainPattern.MatchString(name) {
			return nil, fault("ValidationException", "Invalid domain name %s.", name)
		}
		if slices.Contains(r.Names, name) {
			continue
		}
		r.Names = append(r.Names, name)
		v := validation{DomainName: name, ValidationMethod: r.Method, ValidationStatus: "SUCCESS"}
		if r.Method == "DNS" {
			domain := strings.TrimPrefix(name, "*.")
			token := sha256.Sum256([]byte(c.Account + ":" + domain))
			v.ValidationStatus = "PENDING_VALIDATION"
			v.ResourceRecord = &dnsRecord{"_" + hex.EncodeToString(token[:16]) + "." + domain + ".", "CNAME", "_" + hex.EncodeToString(token[16:]) + ".acm-validations.aws."}
		}
		r.Validation = append(r.Validation, v)
	}
	if r.Method == "EMAIL" {
		if err := s.issue(db, c.Account, r); err != nil {
			return nil, err
		}
	}
	return output{"CertificateArn": r.ARN}, save(db, c.Region, r)
}

func (s *Service) importCertificate(db *sql.DB, c protocol.Caller, in *input) (output, error) {
	pair, err := tls.X509KeyPair(in.Certificate, in.PrivateKey)
	if err != nil {
		return nil, fault("ValidationException", "Invalid certificate or private key: %v", err)
	}
	if len(in.CertificateChain) != 0 && !x509.NewCertPool().AppendCertsFromPEM(in.CertificateChain) {
		return nil, fault("ValidationException", "Invalid certificate chain.")
	}
	r, err := s.newRecord(c, in)
	if err != nil {
		return nil, err
	}
	if in.CertificateArn != "" {
		r, err = load(db, c, in.CertificateArn)
		if err != nil {
			return nil, err
		}
		if r.Method != "" {
			return nil, fault("InvalidArgsException", "Only imported certificates can be reimported.")
		}
	}
	sealer, err := s.keySealer()
	if err != nil {
		return nil, err
	}
	r.Certificate, r.Chain = string(in.Certificate), string(in.CertificateChain)
	r.EncryptedKey = sealer.Seal(in.PrivateKey, r.ARN)
	r.Imported = s.now()
	r.Names = slices.Clone(pair.Leaf.DNSNames)
	name := pair.Leaf.Subject.CommonName
	if name != "" && !slices.Contains(r.Names, name) || len(r.Names) == 0 {
		r.Names = append([]string{name}, r.Names...)
	}
	return output{"CertificateArn": r.ARN}, save(db, c.Region, r)
}

func (s *Service) issue(db *sql.DB, account string, r *record) error {
	ca, err := s.authority(db, account)
	if err != nil {
		return err
	}
	var key crypto.Signer
	switch r.KeyAlgorithm {
	case "EC_prime256v1":
		key, err = ecdsa.GenerateKey(elliptic.P256(), s.opts.Random)
	case "EC_secp384r1":
		key, err = ecdsa.GenerateKey(elliptic.P384(), s.opts.Random)
	default:
		key, err = rsa.GenerateKey(s.opts.Random, 2048)
	}
	if err != nil {
		return err
	}
	now := s.now()
	template := &x509.Certificate{Subject: pkix.Name{CommonName: r.Names[0]}, DNSNames: r.Names,
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(0, 0, 395),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	certificate, privateKey, err := signed(s.opts.Random, template, ca.Leaf, key, ca.PrivateKey.(crypto.Signer))
	if err != nil {
		return err
	}
	sealer, err := s.keySealer()
	if err != nil {
		return err
	}
	r.Certificate, r.EncryptedKey = certificate, sealer.Seal([]byte(privateKey), r.ARN)
	r.Chain, r.Issued = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]})), now
	return nil
}

// AuthorityCertificate is the CA certificate that signs an account's
// certificates, which clients of aws-local trust as they trust ACM's public
// CAs. An account that has never been issued a certificate has no CA, and none
// is made: it returns nil.
func (s *Service) AuthorityCertificate(account string) (*x509.Certificate, error) {
	db, err := s.dbs.For(account)
	if err != nil {
		return nil, err
	}
	var exists int
	if err := db.QueryRow("SELECT COUNT(*) FROM authority").Scan(&exists); err != nil || exists == 0 {
		return nil, err
	}
	ca, err := s.authority(db, account)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(ca.Certificate[0])
}

func (s *Service) authority(db *sql.DB, account string) (*tls.Certificate, error) {
	sealer, err := s.keySealer()
	if err != nil {
		return nil, err
	}
	binding := "acm:authority:" + account
	var raw []byte
	err = db.QueryRow("SELECT body FROM authority WHERE id=1").Scan(&raw)
	var ca [2]string
	if errors.Is(err, sql.ErrNoRows) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), s.opts.Random)
		if err != nil {
			return nil, err
		}
		now := s.now()
		template := &x509.Certificate{Subject: pkix.Name{CommonName: "aws-local ACM CA"}, IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(20, 0, 0)}
		ca[0], ca[1], err = signed(s.opts.Random, template, template, key, key)
		if err != nil {
			return nil, err
		}
		raw, err = json.Marshal(ca)
		if err != nil {
			return nil, err
		}
		if _, err := db.Exec("INSERT INTO authority VALUES (1,?)", sealer.Seal(raw, binding)); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		raw, err = sealer.Open(raw, binding)
		if err != nil {
			return nil, err
		}
	}
	if err := json.Unmarshal(raw, &ca); err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair([]byte(ca[0]), []byte(ca[1]))
	return &pair, err
}

func signed(random io.Reader, template, parent *x509.Certificate, key, signer crypto.Signer) (string, string, error) {
	var serialBytes [16]byte
	_, err := io.ReadFull(random, serialBytes[:])
	serial := new(big.Int).SetBytes(serialBytes[:])
	if serial.Sign() == 0 {
		serial.SetInt64(1)
	}
	if err != nil {
		return "", "", err
	}
	template.SerialNumber = serial
	cert, err := x509.CreateCertificate(random, template, parent, key.Public(), signer)
	if err != nil {
		return "", "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}
func rsaAlgorithm(cert *x509.Certificate) string {
	return fmt.Sprintf("RSA-%d", cert.PublicKey.(*rsa.PublicKey).N.BitLen())
}
func ecAlgorithm(cert *x509.Certificate) string {
	switch cert.PublicKey.(*ecdsa.PublicKey).Curve.Params().BitSize {
	case 256:
		return "EC_prime256v1"
	case 384:
		return "EC_secp384r1"
	default:
		return "EC_secp521r1"
	}
}

func certificateUsages(cert *x509.Certificate) (keyUsage, extended []output) {
	names := []string{"DIGITAL_SIGNATURE", "NON_REPUDIATION", "KEY_ENCIPHERMENT", "DATA_ENCIPHERMENT", "KEY_AGREEMENT",
		"CERTIFICATE_SIGNING", "CRL_SIGNING", "ENCIPHER_ONLY", "DECIPHER_ONLY"}
	for bit, name := range names {
		if cert.KeyUsage&(1<<bit) != 0 {
			keyUsage = append(keyUsage, output{"Name": name})
		}
	}
	names = []string{"ANY", "TLS_WEB_SERVER_AUTHENTICATION", "TLS_WEB_CLIENT_AUTHENTICATION", "CODE_SIGNING",
		"EMAIL_PROTECTION", "IPSEC_END_SYSTEM", "IPSEC_TUNNEL", "IPSEC_USER", "TIME_STAMPING", "OCSP_SIGNING"}
	for _, usage := range cert.ExtKeyUsage {
		if int(usage) < len(names) {
			oid := fmt.Sprintf("1.3.6.1.5.5.7.3.%d", usage)
			if usage == x509.ExtKeyUsageAny {
				oid = "2.5.29.37.0"
			}
			extended = append(extended, output{"Name": names[usage], "OID": oid})
		}
	}
	for _, oid := range cert.UnknownExtKeyUsage {
		extended = append(extended, output{"Name": "CUSTOM", "OID": oid.String()})
	}
	return keyUsage, extended
}

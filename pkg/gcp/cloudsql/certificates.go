package cloudsql

import (
	"crypto"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"gcp-local/pkg/containers/dbserver"
	"gcp-local/pkg/gcp/iamcheck"
)

const certificateSchema = `
CREATE TABLE sql_cas (
 instance TEXT PRIMARY KEY, cert BLOB NOT NULL, key BLOB NOT NULL
);
CREATE TABLE sql_client_certs (
 instance TEXT NOT NULL, fingerprint TEXT NOT NULL, common_name TEXT NOT NULL, cert TEXT NOT NULL,
 PRIMARY KEY(instance, fingerprint), UNIQUE(instance, common_name)
);
`

const rotationSchema = `
CREATE TABLE sql_pending_cas (instance TEXT PRIMARY KEY, cert BLOB NOT NULL, key BLOB NOT NULL);
CREATE TABLE sql_revoked_certs (
 instance TEXT NOT NULL, fingerprint TEXT NOT NULL, cert TEXT NOT NULL, revoked INTEGER NOT NULL,
 PRIMARY KEY(instance, fingerprint)
);
`

var (
	loginTokenOID    = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 54800, 1, 1}
	connectorCertOID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 54800, 1, 2}
)

func (s *Service) caLocked(project, instance string) (*dbserver.CA, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	var der, key []byte
	switch err := db.QueryRow("SELECT cert, key FROM sql_cas WHERE instance = ?", instance).Scan(&der, &key); {
	case errors.Is(err, sql.ErrNoRows):
		return s.replaceCALocked(db, project, instance)
	case err != nil:
		return nil, err
	}
	return decodeCA(der, key)
}

func decodeCA(der, key []byte) (*dbserver.CA, error) {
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
		return nil, errors.New("invalid Cloud SQL CA key")
	}
	return &dbserver.CA{Root: root, Key: signer}, nil
}

func (s *Service) replaceCALocked(db *sql.DB, project, instance string) (*dbserver.CA, error) {
	ca, err := dbserver.NewCA("Cloud SQL CA "+project+":"+instance, s.opts.Now())
	if err != nil {
		return nil, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(ca.Key)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`INSERT INTO sql_cas VALUES (?, ?, ?)
		ON CONFLICT(instance) DO UPDATE SET cert=excluded.cert, key=excluded.key`, instance, ca.Root.Raw, key)
	return ca, err
}

func certSpec(instance string, cert *x509.Certificate) spec {
	fingerprint := sha1.Sum(cert.Raw) // Cloud SQL uses SHA-1 fingerprints as resource identifiers.
	return spec{"kind": "sql#sslCert", "cert": dbserver.CertPEM(cert.Raw), "commonName": cert.Subject.CommonName,
		"instance": instance, "sha1Fingerprint": hex.EncodeToString(fingerprint[:]), "certSerialNumber": cert.SerialNumber.String(),
		"createTime": timestamp(cert.NotBefore), "expirationTime": timestamp(cert.NotAfter)}
}

func connectorDNS(r *row) string {
	sum := sha1.Sum([]byte(str(r.spec, "connectionName")))
	return hex.EncodeToString(sum[:]) + ".sql.localhost"
}

func serverCAMode(r *row) string {
	if mode, ok := path(r.spec, "settings", "ipConfiguration", "serverCaMode").(string); ok && mode != "" {
		return mode
	}
	return "GOOGLE_MANAGED_INTERNAL_CA"
}

func (s *Service) connectSettings(r *http.Request) (any, error) {
	project, name := r.PathValue("project"), r.PathValue("instance")
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if !s.authorized(iamcheck.BearerToken(r), project, name, "cloudsql.instances.connect") {
		return nil, denied()
	}
	ca, err := s.caLocked(project, name)
	if err != nil {
		return nil, err
	}
	info := certSpec(name, ca.Root)
	if s.fallbackCA != nil {
		info["cert"] = str(info, "cert") + dbserver.CertPEM(s.fallbackCA.Root.Raw)
	}
	psc, _ := path(row.spec, "settings", "ipConfiguration", "pscConfig", "pscEnabled").(bool)
	addresses := instanceIPs(row.spec, orDefault(s.opts.ConnectorAddress, "127.0.0.1"))
	return spec{"kind": "sql#connectSettings", "backendType": "SECOND_GEN", "region": row.spec["region"], "databaseVersion": row.spec["databaseVersion"],
		"ipAddresses": addresses, "serverCaCert": info, "dnsName": connectorDNS(row),
		"serverCaMode": serverCAMode(row), "pscEnabled": psc}, nil
}

func parsePublicKey(value string) (crypto.PublicKey, error) {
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
	return nil, invalid("Invalid request: publicKey must contain a PEM-encoded public key.")
}

func (s *Service) ephemeral(r *http.Request) (any, error) {
	project, name := r.PathValue("project"), r.PathValue("instance")
	req, err := body(r)
	if err != nil {
		return nil, err
	}
	key, err := parsePublicKey(orDefault(str(req, "public_key"), str(req, "publicKey")))
	if err != nil {
		return nil, err
	}
	token := str(req, "access_token")
	if token == "" {
		token = str(req, "accessToken")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if !s.authorized(iamcheck.BearerToken(r), project, name, "cloudsql.instances.connect") {
		return nil, denied()
	}
	ca, err := s.caLocked(project, name)
	if err != nil {
		return nil, err
	}
	duration := time.Hour
	if raw := str(req, "validDuration"); raw != "" {
		requested, err := time.ParseDuration(raw)
		if err != nil || requested <= 0 || requested > time.Hour {
			return nil, invalid("Invalid request: validDuration must be between zero and one hour.")
		}
		duration = requested
	}
	template := clientCertificate(str(row.spec, "connectionName"), s.opts.Now().Add(duration))
	template.ExtraExtensions = []pkix.Extension{{Id: connectorCertOID, Value: []byte{0x05, 0x00}}}
	if token != "" {
		p, expiry, err := s.opts.Tokens.ResolveWithExpiry(token)
		if err != nil || p.Member == "" || !s.authorized(token, project, name, "cloudsql.instances.login") ||
			!s.authorized(token, project, name, "cloudsql.instances.connect") {
			return nil, denied()
		}
		if !expiry.IsZero() && expiry.Before(template.NotAfter) {
			template.NotAfter = expiry
		}
		template.ExtraExtensions = append(template.ExtraExtensions, pkix.Extension{Id: loginTokenOID, Value: []byte(p.Member)})
	}
	cert, err := ca.Issue(template, key)
	if err != nil {
		return nil, invalid("Invalid request: public key cannot be signed.")
	}
	return spec{"ephemeralCert": certSpec(name, cert)}, nil
}

func clientCertificate(name string, expiry time.Time) *x509.Certificate {
	return &x509.Certificate{Subject: pkix.Name{CommonName: name}, NotAfter: expiry,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
}

func (s *Service) clientCerts(w http.ResponseWriter, r *http.Request) (any, error) {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.getLocked(project, instance)
	if err != nil {
		return nil, err
	}
	db, _ := s.db(project)
	fingerprint := r.PathValue("fingerprint")
	switch r.Method {
	case http.MethodPost:
		req, err := body(r)
		if err != nil {
			return nil, err
		}
		name := str(req, "commonName")
		if name == "" || len(name) > 64 || strings.HasPrefix(name, "gcp-local-iam:") || strings.ContainsAny(name, "\r\n\x00") {
			return nil, invalid("Invalid request: invalid certificate common name.")
		}
		ca, err := s.caLocked(project, instance)
		if err != nil {
			return nil, err
		}
		pair, err := ca.KeyPair(clientCertificate(name, s.opts.Now().AddDate(10, 0, 0)))
		if err != nil {
			return nil, err
		}
		info := certSpec(instance, pair.Leaf)
		raw, err := json.Marshal(info)
		if err != nil {
			return nil, err
		}
		key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
		if err != nil {
			return nil, err
		}
		result, err := db.Exec("INSERT OR IGNORE INTO sql_client_certs VALUES (?, ?, ?, ?)", instance, info["sha1Fingerprint"], name, string(raw))
		if err != nil {
			return nil, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return nil, &userError{409, "conflict", "A certificate with this common name already exists."}
		}
		op, err := s.newOpLocked(project, "CREATE_SSL_CERTIFICATE", instance, "DONE")
		return spec{"kind": "sql#sslCertsInsert", "operation": s.operation(op, r), "serverCaCert": certSpec(instance, ca.Root),
			"clientCert": spec{"certInfo": info, "certPrivateKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))}}, err
	case http.MethodDelete:
		return s.revokeClientCertLocked(r, db, project, row, fingerprint)

	}
	if fingerprint != "" {
		var raw json.RawMessage
		var value string
		err := db.QueryRow("SELECT cert FROM sql_client_certs WHERE instance=? AND fingerprint=?", instance, fingerprint).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, certNotFound()
		}
		raw = json.RawMessage(value)
		return raw, err
	}
	rows, err := db.Query("SELECT cert FROM sql_client_certs WHERE instance=? ORDER BY common_name", instance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []json.RawMessage{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		items = append(items, json.RawMessage(value))
	}
	return spec{"kind": "sql#sslCertsList", "items": items}, rows.Err()
}

func certNotFound() error {
	return &userError{404, "notFound", "The SSL certificate does not exist."}
}

func (s *Service) revokeClientCertLocked(r *http.Request, db *sql.DB, project string, row *row, fingerprint string) (any, error) {
	instance := row.name
	needsRestart := sslMode(row.spec) == "TRUSTED_CLIENT_CERTIFICATE_REQUIRED"
	if needsRestart && (str(row.spec, "state") != stateRunnable || s.restarting[key(project, instance)]) {
		return nil, &userError{409, "operationInProgress", "The instance is not ready to revoke a certificate."}
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO sql_revoked_certs SELECT instance, fingerprint, cert, ?
  FROM sql_client_certs WHERE instance=? AND fingerprint=?`, s.opts.Now().Unix(), instance, fingerprint)
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil, certNotFound()
	}
	if _, err := tx.Exec("DELETE FROM sql_client_certs WHERE instance=? AND fingerprint=?", instance, fingerprint); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if needsRestart {
		op, err := s.restartLocked(project, instance, "DELETE_SSL_CERTIFICATE")
		return s.operation(op, r), err
	}
	op, err := s.newOpLocked(project, "DELETE_SSL_CERTIFICATE", instance, "DONE")
	return s.operation(op, r), err
}

func (s *Service) serverCAs(_ http.ResponseWriter, r *http.Request) (any, error) {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.getLocked(project, instance)
	if err != nil {
		return nil, err
	}
	ca, err := s.caLocked(project, instance)
	if err != nil {
		return nil, err
	}
	db, _ := s.db(project)
	var pendingCert, pendingKey []byte
	err = db.QueryRow("SELECT cert,key FROM sql_pending_cas WHERE instance=?", instance).Scan(&pendingCert, &pendingKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	active := certSpec(instance, ca.Root)
	if r.Method == http.MethodGet {
		certs := []spec{active}
		if len(pendingCert) != 0 {
			cert, err := x509.ParseCertificate(pendingCert)
			if err != nil {
				return nil, err
			}
			certs = append(certs, certSpec(instance, cert))
		}
		return spec{"kind": "sql#instancesListServerCas", "activeVersion": active["sha1Fingerprint"], "certs": certs}, nil
	}
	if str(row.spec, "state") != stateRunnable || s.restarting[key(project, instance)] {
		return nil, &userError{409, "operationInProgress", "The instance is not ready for CA rotation."}
	}
	if strings.HasSuffix(r.URL.Path, "/addServerCa") {
		if len(pendingCert) != 0 {
			return nil, &userError{409, "conflict", "A pending server CA certificate already exists."}
		}
		next, err := dbserver.NewCA("Cloud SQL CA "+project+":"+instance, s.opts.Now())
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(next.Key)
		if err != nil {
			return nil, err
		}
		if _, err := db.Exec("INSERT INTO sql_pending_cas VALUES (?,?,?)", instance, next.Root.Raw, der); err != nil {
			return nil, err
		}
		op, err := s.newOpLocked(project, "ADD_SERVER_CA", instance, "DONE")
		return s.operation(op, r), err
	}
	req, err := body(r)
	if err != nil {
		return nil, err
	}
	fingerprint, _ := path(req, "rotateServerCaContext", "nextVersion").(string)
	if len(pendingCert) != 0 {
		next, err := decodeCA(pendingCert, pendingKey)
		if err != nil {
			return nil, err
		}
		if fingerprint != "" && fingerprint != certSpec(instance, next.Root)["sha1Fingerprint"] {
			return nil, invalid("Invalid request: nextVersion does not match the pending server CA.")
		}
		tx, err := db.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.Exec("UPDATE sql_cas SET cert=?,key=? WHERE instance=?", pendingCert, pendingKey, instance); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM sql_pending_cas WHERE instance=?", instance); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	} else {
		if fingerprint != "" {
			return nil, invalid("Invalid request: no pending server CA exists.")
		}
		if _, err := s.replaceCALocked(db, project, instance); err != nil {
			return nil, err
		}
	}
	op, err := s.restartLocked(project, instance, "ROTATE_SERVER_CA")
	return s.operation(op, r), err
}

func (s *Service) certificateRevocationsLocked(project, instance string, ca *dbserver.CA) ([]byte, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT cert,revoked FROM sql_revoked_certs WHERE instance=?", instance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revoked []x509.RevocationListEntry
	for rows.Next() {
		var raw string
		var when int64
		if err := rows.Scan(&raw, &when); err != nil {
			return nil, err
		}
		var info spec
		if err := json.Unmarshal([]byte(raw), &info); err != nil {
			return nil, err
		}
		block, _ := pem.Decode([]byte(str(info, "cert")))
		if block == nil {
			return nil, errors.New("invalid stored client certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if cert.CheckSignatureFrom(ca.Root) == nil {
			revoked = append(revoked, x509.RevocationListEntry{SerialNumber: cert.SerialNumber, RevocationTime: time.Unix(when, 0)})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Older CAs may predate native certificate revocation support.
	if len(revoked) == 0 || ca.Root.KeyUsage&x509.KeyUsageCRLSign == 0 {
		return nil, nil
	}
	now := s.opts.Now()
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{Number: big.NewInt(now.UnixNano()),
		ThisUpdate: now, NextUpdate: ca.Root.NotAfter, RevokedCertificateEntries: revoked}, ca.Root, ca.Key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der}), nil
}

func denied() error {
	return &userError{403, "notAuthorized", "The client is not authorized to make this request."}
}

func (s *Service) authorized(token, project, instance, permission string) bool {
	if s.opts.Allowed == nil {
		return true
	}
	p, err := s.opts.Tokens.Resolve(token)
	return err == nil && (p.Admin || p.Member != "" && s.opts.Allowed(p.Member, permission,
		"projects/"+project+"/instances/"+instance))
}

func routeCertificate(leaf *x509.Certificate, ca *dbserver.CA, now time.Time) bool {
	_, err := leaf.Verify(x509.VerifyOptions{Roots: ca.Trust(), CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return err == nil
}

func connectorTLS(pair tls.Certificate, ca *dbserver.CA) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: ca.Trust(), ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
}

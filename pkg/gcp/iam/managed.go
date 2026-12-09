package iam

// Google-managed service account keys, the signBlob and signJwt methods of
// the IAM Credentials API, uploaded keys, the public key endpoints, and
// undeleting service accounts.

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// undeleteWindow is how long a deleted service account can be restored.
const undeleteWindow = 30 * 24 * time.Hour

// managedSchema holds the keys gcp-local keeps for each service account (the
// private halves of system-managed keys) and the accounts deleted in the
// last 30 days.
const managedSchema = `
CREATE TABLE iam_system_keys (
	account     TEXT NOT NULL,
	key_id      TEXT NOT NULL,
	private_key TEXT NOT NULL,
	PRIMARY KEY (account, key_id)
);
CREATE TABLE iam_deleted_accounts (
	unique_id  TEXT PRIMARY KEY,
	email      TEXT NOT NULL,
	spec       TEXT NOT NULL,
	deleted_at INTEGER NOT NULL
);
`

func errSystemKey(name string) error {
	return status.Errorf(codes.FailedPrecondition, "Key %s is managed by Google, so it can't be deleted, disabled or enabled.", name)
}

// systemKey returns the account's Google-managed signing key, making it the
// first time it's needed. Like Google's, it is an RSA key whose public half
// is served at /service_accounts/v1/jwk/EMAIL and listed as SYSTEM_MANAGED.
// Callers hold s.mu.
func (s *Service) systemKey(db *sql.DB, sa *adminpb.ServiceAccount) (string, *rsa.PrivateKey, error) {
	var kid, pemKey string
	err := db.QueryRow(`SELECT key_id, private_key FROM iam_system_keys WHERE account = ? ORDER BY key_id LIMIT 1`, sa.Email).Scan(&kid, &pemKey)
	if err == nil {
		block, _ := pem.Decode([]byte(pemKey))
		if block == nil {
			return "", nil, status.Error(codes.Internal, "The stored signing key is unreadable.")
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return "", nil, err
		}
		priv, ok := k.(*rsa.PrivateKey)
		if !ok {
			return "", nil, status.Error(codes.Internal, "The stored signing key isn't an RSA key.")
		}
		return kid, priv, nil
	}
	if err != sql.ErrNoRows {
		return "", nil, err
	}
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", nil, err
	}
	idBytes := make([]byte, 20)
	rand.Read(idBytes)
	kid = hex.EncodeToString(idBytes)
	now := s.now().UTC().Truncate(time.Second)
	cert, err := selfSignedCert(priv, kid, sa.Email, now)
	if err != nil {
		return "", nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", nil, err
	}
	key := &adminpb.ServiceAccountKey{
		Name:            sa.Name + "/keys/" + kid,
		KeyAlgorithm:    adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_RSA_2048,
		PublicKeyData:   cert,
		ValidAfterTime:  timestamppb.New(now),
		ValidBeforeTime: timestamppb.New(neverExpires),
		KeyOrigin:       adminpb.ServiceAccountKeyOrigin_GOOGLE_PROVIDED,
		KeyType:         adminpb.ListServiceAccountKeysRequest_SYSTEM_MANAGED,
	}
	data, err := protojson.Marshal(key)
	if err != nil {
		return "", nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO iam_service_account_keys (name, account, spec) VALUES (?, ?, ?)`, key.Name, sa.Email, string(data)); err != nil {
		return "", nil, err
	}
	if _, err := tx.Exec(`INSERT INTO iam_system_keys (account, key_id, private_key) VALUES (?, ?, ?)`,
		sa.Email, kid, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))); err != nil {
		return "", nil, err
	}
	return kid, priv, tx.Commit()
}

// ---- Keys uploaded by the user ----

// UploadServiceAccountKey adds a public key (an RSA key in an X.509
// certificate) to a service account, so JWTs signed with its private half
// verify as the account.
func (s *Service) UploadServiceAccountKey(_ context.Context, r *adminpb.UploadServiceAccountKeyRequest) (*adminpb.ServiceAccountKey, error) {
	block, _ := pem.Decode(r.GetPublicKeyData())
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, status.Error(codes.InvalidArgument, "The public key must be an RSA public key wrapped in an X.509 certificate, in PEM form (-----BEGIN CERTIFICATE-----).")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "The certificate can't be read: %v.", err)
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "The certificate's public key isn't an RSA key.")
	}
	alg := adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_RSA_2048
	switch pub.N.BitLen() {
	case 2048:
	case 1024:
		alg = adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_RSA_1024
	default:
		return nil, status.Errorf(codes.InvalidArgument, "The RSA key is %d bits: use 1024 or 2048.", pub.N.BitLen())
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(spki)
	keyID := hex.EncodeToString(sum[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetName())
	if err != nil {
		return nil, err
	}
	key := &adminpb.ServiceAccountKey{
		Name:            sa.Name + "/keys/" + keyID,
		KeyAlgorithm:    alg,
		PublicKeyData:   pem.EncodeToMemory(block),
		ValidAfterTime:  timestamppb.New(cert.NotBefore),
		ValidBeforeTime: timestamppb.New(cert.NotAfter),
		KeyOrigin:       adminpb.ServiceAccountKeyOrigin_USER_PROVIDED,
		KeyType:         adminpb.ListServiceAccountKeysRequest_USER_MANAGED,
	}
	data, err := protojson.Marshal(key)
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`INSERT INTO iam_service_account_keys (name, account, spec) VALUES (?, ?, ?) ON CONFLICT (name) DO NOTHING`, key.Name, sa.Email, string(data))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Service account key %s already exists.", key.Name)
	}
	key.PublicKeyData = nil // returned by GetServiceAccountKey, not here
	return key, nil
}

// ---- Undelete ----

// findDeleted finds a service account deleted less than undeleteWindow ago,
// by unique ID. Callers hold s.mu.
func (s *Service) findDeleted(ref accountRef) (*sql.DB, *adminpb.ServiceAccount, bool) {
	projects := []string{ref.Project}
	if ref.Project == "-" {
		var err error
		if projects, err = gcplocal.ListProjects(s.stateDir); err != nil {
			return nil, nil, false
		}
	}
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			continue
		}
		var spec string
		err = db.QueryRow(`SELECT spec FROM iam_deleted_accounts WHERE unique_id = ? AND deleted_at > ?`,
			ref.ID, s.now().Add(-undeleteWindow).Unix()).Scan(&spec)
		if err != nil {
			continue
		}
		var sa adminpb.ServiceAccount
		if protojson.Unmarshal([]byte(spec), &sa) != nil {
			continue
		}
		return db, &sa, true
	}
	return nil, nil, false
}

// UndeleteServiceAccount restores an account deleted in the last 30 days, by
// its unique ID. It gets back its email and ID, not its keys or its policy.
func (s *Service) UndeleteServiceAccount(_ context.Context, r *adminpb.UndeleteServiceAccountRequest) (*adminpb.UndeleteServiceAccountResponse, error) {
	ref, err := parseAccountName(r.GetName())
	if err != nil {
		return nil, err
	}
	if ref.ID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Undelete takes the account's unique ID, as in projects/PROJECT_ID/serviceAccounts/UNIQUE_ID, not %q.", r.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, ok := s.findDeleted(ref)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Service account %s can't be restored: it doesn't exist, or it was deleted more than 30 days ago.", r.GetName())
	}
	var taken int
	if err := db.QueryRow(`SELECT COUNT(*) FROM iam_service_accounts WHERE email = ?`, sa.Email).Scan(&taken); err != nil {
		return nil, err
	}
	if taken > 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Service account %s already exists within project projects/%s.", sa.Email, sa.ProjectId)
	}
	sa.Etag = etag(sa)
	data, err := protojson.Marshal(sa)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO iam_service_accounts (email, unique_id, spec) VALUES (?, ?, ?)`, sa.Email, sa.UniqueId, string(data)); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM iam_deleted_accounts WHERE unique_id = ?`, sa.UniqueId); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &adminpb.UndeleteServiceAccountResponse{RestoredAccount: sa}, nil
}

// ---- signBlob and signJwt ----

// signingKey returns the account to sign as, with its system-managed key.
func (s *Service) signingKey(name string) (*adminpb.ServiceAccount, string, *rsa.PrivateKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(name)
	if err != nil {
		return nil, "", nil, err
	}
	if sa.Disabled {
		return nil, "", nil, status.Errorf(codes.FailedPrecondition, "Service account %s is disabled.", sa.Email)
	}
	kid, priv, err := s.systemKey(db, sa)
	return sa, kid, priv, err
}

func signRS256(priv *rsa.PrivateKey, data []byte) ([]byte, error) {
	sum := sha256.Sum256(data)
	return rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
}

// serveSign answers signBlob and signJwt. Both sign with the account's
// system-managed key, as Google does, so a verifier reading the account's
// public keys (/service_accounts/v1/jwk/EMAIL) accepts the signature.
func (s *Service) serveSign(w http.ResponseWriter, r *http.Request, verb, account string) {
	var body struct {
		Payload   string   `json:"payload"`
		Delegates []string `json:"delegates"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(http.StatusBadRequest, "INVALID_ARGUMENT", "The request body must be JSON with a payload."))
		return
	}
	if len(body.Delegates) > 0 {
		writeJSON(w, http.StatusNotImplemented, errBody(http.StatusNotImplemented, "UNIMPLEMENTED", "gcp-local doesn't emulate delegation chains: leave delegates empty."))
		return
	}
	fail := func(err error) {
		st, _ := status.FromError(err)
		code := http.StatusInternalServerError
		name := "INTERNAL"
		switch st.Code() {
		case codes.NotFound:
			code, name = http.StatusNotFound, "NOT_FOUND"
		case codes.FailedPrecondition:
			code, name = http.StatusBadRequest, "FAILED_PRECONDITION"
		case codes.InvalidArgument:
			code, name = http.StatusBadRequest, "INVALID_ARGUMENT"
		}
		writeJSON(w, code, errBody(code, name, st.Message()))
	}
	_, kid, priv, err := s.signingKey(account)
	if err != nil {
		fail(err)
		return
	}
	switch verb {
	case "signBlob":
		blob, err := base64.StdEncoding.DecodeString(body.Payload)
		if err != nil || body.Payload == "" {
			writeJSON(w, http.StatusBadRequest, errBody(http.StatusBadRequest, "INVALID_ARGUMENT", "The payload must be base64-encoded bytes."))
			return
		}
		sig, err := signRS256(priv, blob)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"keyId": kid, "signedBlob": base64.StdEncoding.EncodeToString(sig)})
	case "signJwt":
		var claims map[string]any
		if err := json.Unmarshal([]byte(body.Payload), &claims); err != nil || claims == nil {
			writeJSON(w, http.StatusBadRequest, errBody(http.StatusBadRequest, "INVALID_ARGUMENT", "The payload must be a JSON object: the JWT's claim set."))
			return
		}
		header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
		enc := base64.RawURLEncoding
		signed := enc.EncodeToString(header) + "." + enc.EncodeToString([]byte(body.Payload))
		sig, err := signRS256(priv, []byte(signed))
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"keyId": kid, "signedJwt": signed + "." + enc.EncodeToString(sig)})
	}
}

// ---- Public keys ----

// CertsHandler serves a service account's public keys, at the paths Google
// serves them: /robot/v1/metadata/x509/EMAIL and
// /service_accounts/v1/metadata/x509/EMAIL (a JSON object of key ID to PEM
// certificate), and /service_accounts/v1/jwk/EMAIL (a JSON Web Key Set).
// Mount it under both /robot and /service_accounts on the gateway. Disabled
// keys aren't served.
func (s *Service) CertsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/")
		rest = strings.TrimPrefix(rest, "metadata/")
		format, email, ok := strings.Cut(rest, "/")
		if r.Method != http.MethodGet && r.Method != http.MethodHead || !ok || (format != "x509" && format != "jwk") || email == "" {
			writeJSON(w, http.StatusNotFound, errBody(http.StatusNotFound, "NOT_FOUND", "gcp-local serves service account public keys at /service_accounts/v1/jwk/EMAIL and /robot/v1/metadata/x509/EMAIL."))
			return
		}
		if unescaped, err := url.PathUnescape(email); err == nil {
			email = unescaped
		}
		certs, err := s.publicKeys(email)
		if err != nil {
			writeJSON(w, http.StatusNotFound, errBody(http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("Service account %s does not exist.", email)))
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		if format == "x509" {
			out := map[string]string{}
			for id, c := range certs {
				out[id] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		keys := []map[string]string{}
		for id, c := range certs {
			pub, ok := c.PublicKey.(*rsa.PublicKey)
			if !ok {
				continue
			}
			keys = append(keys, map[string]string{
				"kty": "RSA", "alg": "RS256", "use": "sig", "kid": id,
				"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
	})
}

// publicKeys returns the certificates of an account's enabled keys, by key
// ID. A new account gets its system-managed key here if it has none.
func (s *Service) publicKeys(email string) (map[string]*x509.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount("projects/-/serviceAccounts/" + email)
	if err != nil {
		return nil, err
	}
	if _, _, err := s.systemKey(db, sa); err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM iam_service_account_keys WHERE account = ? ORDER BY name`, sa.Email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*x509.Certificate{}
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		var key adminpb.ServiceAccountKey
		if err := protojson.Unmarshal([]byte(spec), &key); err != nil {
			return nil, err
		}
		block, _ := pem.Decode(key.PublicKeyData)
		if key.Disabled || block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		out[key.Name[strings.LastIndex(key.Name, "/")+1:]] = cert
	}
	return out, rows.Err()
}

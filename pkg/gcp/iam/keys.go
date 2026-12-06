package iam

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Service account keys. Keys are real RSA keys, so code that signs with a
// downloaded key file works; the private key is returned once, at creation,
// and not stored.

// neverExpires is the valid_before_time IAM gives user-managed keys.
var neverExpires = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

func (s *Service) CreateServiceAccountKey(_ context.Context, r *adminpb.CreateServiceAccountKeyRequest) (*adminpb.ServiceAccountKey, error) {
	keyType := r.GetPrivateKeyType()
	if keyType == adminpb.ServiceAccountPrivateKeyType_TYPE_UNSPECIFIED {
		keyType = adminpb.ServiceAccountPrivateKeyType_TYPE_GOOGLE_CREDENTIALS_FILE
	}
	if keyType != adminpb.ServiceAccountPrivateKeyType_TYPE_GOOGLE_CREDENTIALS_FILE {
		return nil, status.Error(codes.Unimplemented, "gcp-local only creates keys as JSON credentials files (TYPE_GOOGLE_CREDENTIALS_FILE).")
	}
	alg := r.GetKeyAlgorithm()
	bits := 2048
	switch alg {
	case adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_UNSPECIFIED:
		alg = adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_RSA_2048
	case adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_RSA_2048:
	case adminpb.ServiceAccountKeyAlgorithm_KEY_ALG_RSA_1024:
		bits = 1024
	}

	s.mu.Lock()
	_, sa, err := s.findAccount(r.GetName())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// Generate outside the lock: RSA key generation takes a while.
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		return nil, err
	}
	idBytes := make([]byte, 20)
	rand.Read(idBytes)
	keyID := hex.EncodeToString(idBytes)
	now := s.now().UTC().Truncate(time.Second)
	cert, err := selfSignedCert(priv, keyID, sa.Email, now)
	if err != nil {
		return nil, err
	}
	credentials, err := credentialsFile(sa, keyID, priv, s.tokenURL)
	if err != nil {
		return nil, err
	}
	key := &adminpb.ServiceAccountKey{
		Name:            sa.Name + "/keys/" + keyID,
		PrivateKeyType:  keyType,
		KeyAlgorithm:    alg,
		PublicKeyData:   cert,
		ValidAfterTime:  timestamppb.New(now),
		ValidBeforeTime: timestamppb.New(neverExpires),
		KeyOrigin:       adminpb.ServiceAccountKeyOrigin_GOOGLE_PROVIDED,
		KeyType:         adminpb.ListServiceAccountKeysRequest_USER_MANAGED,
	}
	data, err := protojson.Marshal(key)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetName()) // it may have been deleted meanwhile
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`INSERT INTO iam_service_account_keys (name, account, spec) VALUES (?, ?, ?)`, key.Name, sa.Email, string(data)); err != nil {
		return nil, err
	}
	key.PrivateKeyData = credentials
	key.PublicKeyData = nil // returned by GetServiceAccountKey, not here
	return key, nil
}

// credentialsFile is the JSON key file IAM returns, as client libraries read it.
func credentialsFile(sa *adminpb.ServiceAccount, keyID string, priv *rsa.PrivateKey, tokenURL string) ([]byte, error) {
	if tokenURL == "" {
		tokenURL = "https://oauth2.googleapis.com/token"
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(map[string]string{
		"type":                        "service_account",
		"project_id":                  sa.ProjectId,
		"private_key_id":              keyID,
		"private_key":                 string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":                sa.Email,
		"client_id":                   sa.UniqueId,
		"auth_uri":                    "https://accounts.google.com/o/oauth2/auth",
		"token_uri":                   tokenURL,
		"auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
		"client_x509_cert_url":        "https://www.googleapis.com/robot/v1/metadata/x509/" + url.PathEscape(sa.Email),
		"universe_domain":             "googleapis.com",
	}, "", "  ")
}

// selfSignedCert is the key's public half as an X.509 certificate (PEM), the
// form IAM serves public keys in.
func selfSignedCert(priv *rsa.PrivateKey, keyID, email string, now time.Time) ([]byte, error) {
	serial, _ := new(big.Int).SetString(keyID[:16], 16)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: email},
		NotBefore:    now,
		NotAfter:     neverExpires,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// loadKey reads a key. Callers hold s.mu.
func (s *Service) loadKey(name string) (*sql.DB, *adminpb.ServiceAccountKey, error) {
	ref, keyID, err := parseKeyName(name)
	if err != nil {
		return nil, nil, err
	}
	accountName := "projects/" + ref.Project + "/serviceAccounts/" + ref.Email + ref.ID
	db, sa, err := s.findAccount(accountName)
	if err != nil {
		return nil, nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM iam_service_account_keys WHERE name = ?`, sa.Name+"/keys/"+keyID).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, nil, status.Errorf(codes.NotFound, "Service account key %s does not exist.", name)
	}
	if err != nil {
		return nil, nil, err
	}
	var key adminpb.ServiceAccountKey
	if err := protojson.Unmarshal([]byte(spec), &key); err != nil {
		return nil, nil, err
	}
	return db, &key, nil
}

// withPublicKey returns the key with its public key in the requested form
// (none by default, as in IAM).
func withPublicKey(key *adminpb.ServiceAccountKey, t adminpb.ServiceAccountPublicKeyType) (*adminpb.ServiceAccountKey, error) {
	certPEM := key.PublicKeyData
	key.PublicKeyData = nil
	switch t {
	case adminpb.ServiceAccountPublicKeyType_TYPE_X509_PEM_FILE:
		key.PublicKeyData = certPEM
	case adminpb.ServiceAccountPublicKeyType_TYPE_RAW_PUBLIC_KEY:
		block, _ := pem.Decode(certPEM)
		if block == nil {
			return nil, status.Error(codes.Internal, "The stored public key is unreadable.")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if key.PublicKeyData, err = x509.MarshalPKIXPublicKey(cert.PublicKey); err != nil {
			return nil, err
		}
	}
	return key, nil
}

func (s *Service) GetServiceAccountKey(_ context.Context, r *adminpb.GetServiceAccountKeyRequest) (*adminpb.ServiceAccountKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, key, err := s.loadKey(r.GetName())
	if err != nil {
		return nil, err
	}
	return withPublicKey(key, r.GetPublicKeyType())
}

func (s *Service) ListServiceAccountKeys(_ context.Context, r *adminpb.ListServiceAccountKeysRequest) (*adminpb.ListServiceAccountKeysResponse, error) {
	// Without key types every key is listed, as in IAM.
	want := map[adminpb.ListServiceAccountKeysRequest_KeyType]bool{}
	for _, t := range r.GetKeyTypes() {
		want[t] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sa, err := s.findAccount(r.GetName())
	if err != nil {
		return nil, err
	}
	if len(want) == 0 || want[adminpb.ListServiceAccountKeysRequest_SYSTEM_MANAGED] {
		if _, _, err := s.systemKey(db, sa); err != nil {
			return nil, err
		}
	}
	rows, err := db.Query(`SELECT spec FROM iam_service_account_keys WHERE account = ? ORDER BY name`, sa.Email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &adminpb.ListServiceAccountKeysResponse{}
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		var key adminpb.ServiceAccountKey
		if err := protojson.Unmarshal([]byte(spec), &key); err != nil {
			return nil, err
		}
		if len(want) > 0 && !want[key.KeyType] {
			continue
		}
		key.PublicKeyData = nil
		res.Keys = append(res.Keys, &key)
	}
	return res, rows.Err()
}

func (s *Service) DeleteServiceAccountKey(_ context.Context, r *adminpb.DeleteServiceAccountKeyRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, key, err := s.loadKey(r.GetName())
	if err != nil {
		return nil, err
	}
	if key.KeyType == adminpb.ListServiceAccountKeysRequest_SYSTEM_MANAGED {
		return nil, errSystemKey(key.Name)
	}
	_, err = db.Exec(`DELETE FROM iam_service_account_keys WHERE name = ?`, key.Name)
	return &emptypb.Empty{}, err
}

func (s *Service) setKeyDisabled(name string, disabled bool) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, key, err := s.loadKey(name)
	if err != nil {
		return nil, err
	}
	if key.KeyType == adminpb.ListServiceAccountKeysRequest_SYSTEM_MANAGED {
		return nil, errSystemKey(key.Name)
	}
	key.Disabled = disabled
	data, err := protojson.Marshal(key)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`UPDATE iam_service_account_keys SET spec = ? WHERE name = ?`, string(data), key.Name)
	return &emptypb.Empty{}, err
}

func (s *Service) DisableServiceAccountKey(_ context.Context, r *adminpb.DisableServiceAccountKeyRequest) (*emptypb.Empty, error) {
	return s.setKeyDisabled(r.GetName(), true)
}

func (s *Service) EnableServiceAccountKey(_ context.Context, r *adminpb.EnableServiceAccountKeyRequest) (*emptypb.Empty, error) {
	return s.setKeyDisabled(r.GetName(), false)
}

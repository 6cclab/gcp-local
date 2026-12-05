package kms

// Import jobs: wrap your own key material with an import job's public key,
// and import it as a new key version. gcp-local supports the RSA wrapping
// methods: RSA-AES key wrap (RSA_OAEP_3072_SHA1_AES_256, 4096 and the SHA-256
// forms) and direct RSA-OAEP (RSA_OAEP_3072_SHA256, RSA_OAEP_4096_SHA256).
// The HPKE methods (ML-KEM, X-Wing) aren't built. The wrapping private key
// is kept sealed, like key material, and an import job expires three days
// after it's created.

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// importJobLifetime is how long an import job can be used, as in Cloud KMS.
const importJobLifetime = 3 * 24 * time.Hour

type importMethod struct {
	bits int
	hash crypto.Hash
	aes  bool // RSA-AES key wrap rather than RSA-OAEP of the key itself
}

var importMethods = map[kmspb.ImportJob_ImportMethod]importMethod{
	kmspb.ImportJob_RSA_OAEP_3072_SHA1_AES_256:   {3072, crypto.SHA1, true},
	kmspb.ImportJob_RSA_OAEP_4096_SHA1_AES_256:   {4096, crypto.SHA1, true},
	kmspb.ImportJob_RSA_OAEP_3072_SHA256_AES_256: {3072, crypto.SHA256, true},
	kmspb.ImportJob_RSA_OAEP_4096_SHA256_AES_256: {4096, crypto.SHA256, true},
	kmspb.ImportJob_RSA_OAEP_3072_SHA256:         {3072, crypto.SHA256, false},
	kmspb.ImportJob_RSA_OAEP_4096_SHA256:         {4096, crypto.SHA256, false},
}

func parseImportJob(name string) (ringName, error) {
	i := strings.LastIndex(name, "/importJobs/")
	if i < 0 || !idPattern.MatchString(name[i+len("/importJobs/"):]) {
		return ringName{}, status.Errorf(codes.InvalidArgument, "Invalid import job name %q: use KEY_RING_NAME/importJobs/IMPORT_JOB_ID.", name)
	}
	return parseRing(name[:i])
}

func (s *Service) CreateImportJob(_ context.Context, r *kmspb.CreateImportJobRequest) (*kmspb.ImportJob, error) {
	ring, err := parseRing(r.GetParent())
	if err != nil {
		return nil, err
	}
	name := r.GetParent() + "/importJobs/" + r.GetImportJobId()
	if _, err := parseImportJob(name); err != nil {
		return nil, err
	}
	in := r.GetImportJob()
	method, ok := importMethods[in.GetImportMethod()]
	switch {
	case in.GetImportMethod() == kmspb.ImportJob_IMPORT_METHOD_UNSPECIFIED:
		return nil, status.Error(codes.InvalidArgument, "The import job needs an import_method.")
	case !ok:
		return nil, status.Errorf(codes.Unimplemented, "gcp-local doesn't build the %s import method: use one of the RSA_OAEP_* methods.", in.GetImportMethod())
	case in.GetProtectionLevel() == kmspb.ProtectionLevel_PROTECTION_LEVEL_UNSPECIFIED:
		return nil, status.Error(codes.InvalidArgument, "The import job needs a protection_level: SOFTWARE or HSM.")
	case in.GetProtectionLevel() != kmspb.ProtectionLevel_SOFTWARE && in.GetProtectionLevel() != kmspb.ProtectionLevel_HSM:
		return nil, status.Errorf(codes.Unimplemented, "gcp-local emulates SOFTWARE and HSM import jobs, not %s.", in.GetProtectionLevel())
	}
	// RSA key generation is slow: do it before taking the lock.
	priv, err := rsa.GenerateKey(rand.Reader, method.bits)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(ring.Project)
	if err != nil {
		return nil, err
	}
	if found, err := load(db, "kms_key_rings", ring.String(), &kmspb.KeyRing{}); err != nil {
		return nil, err
	} else if !found {
		return nil, status.Errorf(codes.NotFound, "KeyRing %s not found.", ring)
	}
	if found, err := load(db, "kms_import_jobs", name, &kmspb.ImportJob{}); err != nil {
		return nil, err
	} else if found {
		return nil, status.Errorf(codes.AlreadyExists, "ImportJob %s already exists.", name)
	}
	now := s.now()
	job := &kmspb.ImportJob{Name: name, ImportMethod: in.GetImportMethod(), ProtectionLevel: in.GetProtectionLevel(),
		CreateTime: timestamppb.New(now), GenerateTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(importJobLifetime)),
		State: kmspb.ImportJob_ACTIVE}
	if err := s.saveImportJobLocked(db, job, der); err != nil {
		return nil, err
	}
	return s.importJobView(job, &priv.PublicKey)
}

func (s *Service) saveImportJobLocked(db *sql.DB, job *kmspb.ImportJob, material []byte) error {
	data, err := protojson.Marshal(job)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO kms_import_jobs (name, spec, material) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, job.Name, string(data), s.sealer.Seal(material, job.Name))
	return err
}

// loadImportJobLocked reads an import job and its wrapping key, and applies
// expiry: after its lifetime the job is EXPIRED and has no public key.
func (s *Service) loadImportJobLocked(db *sql.DB, name string) (*kmspb.ImportJob, *rsa.PrivateKey, error) {
	var spec string
	var sealed []byte
	err := db.QueryRow(`SELECT spec, material FROM kms_import_jobs WHERE name = ?`, name).Scan(&spec, &sealed)
	if err == sql.ErrNoRows {
		return nil, nil, status.Errorf(codes.NotFound, "ImportJob %s not found.", name)
	}
	if err != nil {
		return nil, nil, err
	}
	job := &kmspb.ImportJob{}
	if err := protojson.Unmarshal([]byte(spec), job); err != nil {
		return nil, nil, err
	}
	if job.State == kmspb.ImportJob_ACTIVE && !s.now().Before(job.ExpireTime.AsTime()) {
		job.State, job.ExpireEventTime = kmspb.ImportJob_EXPIRED, job.ExpireTime
		data, err := protojson.Marshal(job)
		if err != nil {
			return nil, nil, err
		}
		// The wrapping key is no longer needed: drop it.
		if _, err := db.Exec(`UPDATE kms_import_jobs SET spec = ?, material = NULL WHERE name = ?`, string(data), name); err != nil {
			return nil, nil, err
		}
		sealed = nil
	}
	if len(sealed) == 0 {
		return job, nil, nil
	}
	der, err := s.sealer.Open(sealed, name)
	if err != nil {
		return nil, nil, err
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, nil, err
	}
	return job, k.(*rsa.PrivateKey), nil
}

// importJobView is what the API returns: the public key only while active.
func (s *Service) importJobView(job *kmspb.ImportJob, pub *rsa.PublicKey) (*kmspb.ImportJob, error) {
	out := proto.Clone(job).(*kmspb.ImportJob)
	if out.State != kmspb.ImportJob_ACTIVE || pub == nil {
		return out, nil
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	out.PublicKey = &kmspb.ImportJob_WrappingPublicKey{Pem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}
	return out, nil
}

func publicOf(priv *rsa.PrivateKey) *rsa.PublicKey {
	if priv == nil {
		return nil
	}
	return &priv.PublicKey
}

func (s *Service) GetImportJob(_ context.Context, r *kmspb.GetImportJobRequest) (*kmspb.ImportJob, error) {
	ring, err := parseImportJob(r.GetName())
	if err != nil {
		return nil, err
	}
	if f := r.GetPublicKeyFormat(); f != kmspb.PublicKey_PUBLIC_KEY_FORMAT_UNSPECIFIED && f != kmspb.PublicKey_PEM {
		return nil, status.Errorf(codes.InvalidArgument, "The RSA import methods' public keys are PEM, not %s.", f)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(ring.Project)
	if err != nil {
		return nil, err
	}
	job, priv, err := s.loadImportJobLocked(db, r.GetName())
	if err != nil {
		return nil, err
	}
	return s.importJobView(job, publicOf(priv))
}

func (s *Service) ListImportJobs(_ context.Context, r *kmspb.ListImportJobsRequest) (*kmspb.ListImportJobsResponse, error) {
	ring, err := parseRing(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(ring.Project)
	if err != nil {
		return nil, err
	}
	names, err := namesUnder(db, "kms_import_jobs", r.GetParent()+"/importJobs/")
	if err != nil {
		return nil, err
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &kmspb.ListImportJobsResponse{NextPageToken: next, TotalSize: int32(len(names))}
	for _, n := range pg {
		job, priv, err := s.loadImportJobLocked(db, n)
		if err != nil {
			return nil, err
		}
		v, err := s.importJobView(job, publicOf(priv))
		if err != nil {
			return nil, err
		}
		out.ImportJobs = append(out.ImportJobs, v)
	}
	return out, nil
}

// unwrapKey recovers key material wrapped for an import job's method.
func unwrapKey(m importMethod, priv *rsa.PrivateKey, wrapped []byte) ([]byte, error) {
	newHash := sha256.New
	if m.hash == crypto.SHA1 {
		newHash = sha1.New
	}
	size := priv.Size()
	if !m.aes {
		if len(wrapped) != size {
			return nil, fmt.Errorf("the wrapped key is %d bytes: RSA-OAEP with a %d-bit key gives %d", len(wrapped), m.bits, size)
		}
		return rsa.DecryptOAEP(newHash(), nil, priv, wrapped, nil)
	}
	if len(wrapped) <= size {
		return nil, fmt.Errorf("the wrapped key is %d bytes: it needs the %d-byte RSA part, then the AES-wrapped key", len(wrapped), size)
	}
	aesKey, err := rsa.DecryptOAEP(newHash(), nil, priv, wrapped[:size], nil)
	if err != nil {
		return nil, fmt.Errorf("the RSA part doesn't decrypt with the import job's key: %w", err)
	}
	if len(aesKey) != 32 {
		return nil, fmt.Errorf("the ephemeral AES key is %d bytes: it must be 32", len(aesKey))
	}
	return kwpUnwrap(aesKey, wrapped[size:])
}

// checkImported checks that key material has the shape an algorithm needs:
// the bytes of a symmetric key, or a PKCS #8 private key of the right type
// and size.
func checkImported(algo kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm, material []byte) error {
	a := algorithms[algo]
	if a.pq != nil {
		return status.Errorf(codes.Unimplemented, "gcp-local doesn't import %s keys.", algo)
	}
	if a.keyLen > 0 {
		if len(material) != a.keyLen {
			return status.Errorf(codes.InvalidArgument, "The imported key is %d bytes: %s needs %d.", len(material), algo, a.keyLen)
		}
		return nil
	}
	if a.purpose == mac {
		if len(material) == 0 || len(material) > 128 {
			return status.Errorf(codes.InvalidArgument, "The imported key is %d bytes: %s needs 1 to 128.", len(material), algo)
		}
		return nil
	}
	k, err := x509.ParsePKCS8PrivateKey(material)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "The imported key isn't a PKCS #8 private key: %v.", err)
	}
	name := algo.String()
	rsaKey, isRSA := k.(*rsa.PrivateKey)
	switch {
	case isRSA != strings.HasPrefix(name, "RSA_"):
		return status.Errorf(codes.InvalidArgument, "The imported key is %T: %s needs another kind of key.", k, algo)
	case isRSA:
		for _, bits := range []int{2048, 3072, 4096} {
			if strings.Contains(name, fmt.Sprint(bits)) && rsaKey.N.BitLen() != bits {
				return status.Errorf(codes.InvalidArgument, "The imported RSA key is %d bits: %s needs %d.", rsaKey.N.BitLen(), algo, bits)
			}
		}
	case strings.HasPrefix(name, "EC_SIGN_ED25519") != (fmt.Sprintf("%T", k) == "ed25519.PrivateKey"):
		return status.Errorf(codes.InvalidArgument, "The imported key is %T: %s needs another kind of key.", k, algo)
	}
	return nil
}

// ImportCryptoKeyVersion unwraps key material with an import job's key and
// stores it as a new, enabled version of a key.
func (s *Service) ImportCryptoKeyVersion(_ context.Context, r *kmspb.ImportCryptoKeyVersionRequest) (*kmspb.CryptoKeyVersion, error) {
	wrapped := r.GetRsaAesWrappedKey()
	if len(wrapped) == 0 {
		wrapped = r.GetWrappedKey()
	}
	switch {
	case r.GetAlgorithm() == kmspb.CryptoKeyVersion_CRYPTO_KEY_VERSION_ALGORITHM_UNSPECIFIED:
		return nil, status.Error(codes.InvalidArgument, "The request needs the algorithm of the key being imported.")
	case r.GetImportJob() == "":
		return nil, status.Error(codes.InvalidArgument, "The request needs the import_job that wrapped the key.")
	case len(wrapped) == 0:
		return nil, status.Error(codes.InvalidArgument, "The request needs the wrapped key: rsa_aes_wrapped_key.")
	case r.GetCryptoKeyVersion() != "":
		return nil, status.Error(codes.Unimplemented, "gcp-local imports into a new version only: leave crypto_key_version empty.")
	}
	if _, ok := algorithms[r.GetAlgorithm()]; !ok {
		return nil, status.Errorf(codes.Unimplemented, "gcp-local doesn't emulate the %s algorithm.", r.GetAlgorithm())
	}
	ring, err := parseImportJob(r.GetImportJob())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	if want := algorithms[r.GetAlgorithm()].purpose; want != k.Purpose {
		return nil, status.Errorf(codes.InvalidArgument, "The %s algorithm isn't for %s keys.", r.GetAlgorithm(), k.Purpose)
	}
	keyRing, _, _ := parseKey(k.Name)
	if keyRing.Project != ring.Project || keyRing.Location != ring.Location {
		return nil, status.Errorf(codes.InvalidArgument, "The import job %s is in another project or location than the key %s.", r.GetImportJob(), k.Name)
	}
	job, priv, err := s.loadImportJobLocked(db, r.GetImportJob())
	if err != nil {
		return nil, err
	}
	if job.State != kmspb.ImportJob_ACTIVE || priv == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "The import job %s is %s: create another one.", job.Name, job.State)
	}
	if job.ProtectionLevel != k.GetVersionTemplate().GetProtectionLevel() {
		return nil, status.Errorf(codes.FailedPrecondition, "The import job's protection level is %s, but the key's is %s.", job.ProtectionLevel, k.GetVersionTemplate().GetProtectionLevel())
	}
	material, err := unwrapKey(importMethods[job.ImportMethod], priv, wrapped)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Import failed: %v.", err)
	}
	if err := checkImported(r.GetAlgorithm(), material); err != nil {
		return nil, err
	}
	var n int
	db.QueryRow(`SELECT COALESCE(MAX(number), 0) FROM kms_versions WHERE key = ?`, k.Name).Scan(&n)
	now := s.now()
	ver := &version{material: material, v: &kmspb.CryptoKeyVersion{
		Name: k.Name + "/cryptoKeyVersions/" + fmt.Sprint(n+1), State: kmspb.CryptoKeyVersion_ENABLED,
		ProtectionLevel: k.GetVersionTemplate().GetProtectionLevel(), Algorithm: r.GetAlgorithm(),
		CreateTime: timestamppb.New(now), ImportJob: job.Name, ImportTime: timestamppb.New(now),
	}}
	if err := s.saveVersionLocked(db, k.Name, n+1, ver); err != nil {
		return nil, err
	}
	if err := s.adoptPrimaryLocked(db, k, ver); err != nil {
		return nil, err
	}
	return ver.v, nil
}

// adoptPrimaryLocked makes a symmetric key's first version its primary one.
func (s *Service) adoptPrimaryLocked(db *sql.DB, k *kmspb.CryptoKey, ver *version) error {
	if k.Purpose != encrypt || k.Primary != nil {
		return nil
	}
	k.Primary = ver.v
	return save(db, "kms_keys", k.Name, k)
}

// Package kms emulates Cloud KMS: key rings, keys and versions, with real
// cryptography: symmetric encryption, asymmetric signing and decryption, and
// MACs. Key material is generated locally and kept sealed in the state
// directory. As in Cloud KMS, key rings and keys can't be deleted while they
// hold key material; a version's destruction is scheduled, then happens.
package kms

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
	"github.com/6cclab/stackyard/pkg/seal"
)

// KeyFile seals KMS key material, in the state directory.
const KeyFile = "kms.key"

const migrationKey = "kms"

var migrations = []string{`
CREATE TABLE kms_key_rings (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE kms_keys (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE kms_versions (
	name     TEXT PRIMARY KEY,
	key      TEXT NOT NULL,
	number   INTEGER NOT NULL,
	spec     TEXT NOT NULL,
	material BLOB
);
`, `
CREATE TABLE kms_import_jobs (
	name     TEXT PRIMARY KEY,
	spec     TEXT NOT NULL,
	material BLOB
);
CREATE TABLE kms_key_handles (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE kms_autokey_configs (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
` + lro.Schema("kms_operations")}

// defaultDestroyDelay is how long a version waits between destroy and its
// destruction, unless its key says otherwise.
const defaultDestroyDelay = 30 * 24 * time.Hour

// maxData caps plaintexts, as Cloud KMS does (64 KiB).
const maxData = 64 << 10

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	idPattern       = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,63}$`)
)

// Service is the Cloud KMS API.
type Service struct {
	kmspb.UnimplementedKeyManagementServiceServer
	iampb.UnimplementedIAMPolicyServer
	*lro.Store

	stateDir string
	now      func() time.Time
	sealer   *seal.Sealer

	mu      sync.Mutex
	dbs     map[string]*sql.DB
	folders *sql.DB // folders' Autokey configs
}

// Open opens the service. now is the clock; nil means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	sl, err := seal.FromFile(filepath.Join(stateDir, KeyFile))
	if err != nil {
		return nil, err
	}
	s := &Service{stateDir: stateDir, now: now, sealer: sl, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "kms_operations", Lock: &s.mu, DB: s.db}
	return s, nil
}

// Close closes the databases.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	if s.folders != nil {
		errs = append(errs, s.folders.Close())
		s.folders = nil
	}
	return errors.Join(errs...)
}

// Handler serves the API: gRPC, and REST under /v1/, IAM policies on key
// rings and keys included.
func (s *Service) Handler() (http.Handler, error) {
	g := rest.NewGRPCServer()
	kmspb.RegisterKeyManagementServiceServer(g, s)
	iampb.RegisterIAMPolicyServer(g, s)
	autokey, admin := autokeyServer{s: s}, autokeyAdminServer{s: s}
	kmspb.RegisterAutokeyServer(g, autokey)
	kmspb.RegisterAutokeyAdminServer(g, admin)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{}
	if err := r.Register(kmspb.File_google_cloud_kms_v1_service_proto.Services().ByName("KeyManagementService"), s); err != nil {
		return nil, err
	}
	if err := r.Register(kmspb.File_google_cloud_kms_v1_autokey_proto.Services().ByName("Autokey"), autokey); err != nil {
		return nil, err
	}
	if err := r.Register(kmspb.File_google_cloud_kms_v1_autokey_admin_proto.Services().ByName("AutokeyAdmin"), admin); err != nil {
		return nil, err
	}
	if err := s.Store.RegisterRegionalREST(r, false); err != nil {
		return nil, err
	}
	// Cloud KMS has no way to delete an import job (they expire), so Google
	// answers 404 to the DELETE Terraform sends on destroy, which Terraform
	// takes as gone.
	getJob := kmspb.File_google_cloud_kms_v1_service_proto.Services().ByName("KeyManagementService").Methods().ByName("GetImportJob")
	del := &annotations.HttpRule{Pattern: &annotations.HttpRule_Delete{Delete: "/v1/{name=projects/*/locations/*/keyRings/*/importJobs/*}"}}
	if err := r.AddRule(getJob, del, noImportJobDelete{}); err != nil {
		return nil, err
	}
	iam := iampb.File_google_iam_v1_iam_policy_proto.Services().ByName("IAMPolicy").Methods()
	for _, res := range []string{"projects/*/locations/*/keyRings/*", "projects/*/locations/*/keyRings/*/cryptoKeys/*"} {
		for _, m := range []string{"getIamPolicy", "setIamPolicy", "testIamPermissions"} {
			md := iam.ByName(protoName(m))
			rule := &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v1/{resource=" + res + "}:" + m}, Body: "*"}
			if m == "getIamPolicy" {
				rule = &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=" + res + "}:" + m}}
			}
			if err := r.AddRule(md, rule, s); err != nil {
				return nil, err
			}
		}
	}
	return rest.Mux(g, r), nil
}

func protoName(verb string) protoreflect.Name {
	return protoreflect.Name(strings.ToUpper(verb[:1]) + verb[1:])
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// ---- Names ----

type ringName struct{ Project, Location, Ring string }

func (r ringName) String() string {
	return "projects/" + r.Project + "/locations/" + r.Location + "/keyRings/" + r.Ring
}

func parseLocation(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	return p[1], p[3], nil
}

func parseRing(name string) (ringName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "keyRings" || !idPattern.MatchString(p[5]) {
		return ringName{}, status.Errorf(codes.InvalidArgument, "Invalid key ring name %q: use projects/PROJECT_ID/locations/LOCATION/keyRings/KEY_RING_ID.", name)
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	return ringName{project, location, p[5]}, err
}

// parseKey splits a key name into its ring and key ID.
func parseKey(name string) (ringName, string, error) {
	i := strings.LastIndex(name, "/cryptoKeys/")
	if i < 0 || !idPattern.MatchString(name[i+len("/cryptoKeys/"):]) {
		return ringName{}, "", status.Errorf(codes.InvalidArgument, "Invalid key name %q: use KEY_RING_NAME/cryptoKeys/KEY_ID.", name)
	}
	r, err := parseRing(name[:i])
	return r, name[i+len("/cryptoKeys/"):], err
}

// parseVersion splits a version name into its key name and number.
func parseVersion(name string) (ringName, string, int, error) {
	i := strings.LastIndex(name, "/cryptoKeyVersions/")
	if i < 0 {
		return ringName{}, "", 0, status.Errorf(codes.InvalidArgument, "Invalid key version name %q: use KEY_NAME/cryptoKeyVersions/N.", name)
	}
	n, err := strconv.Atoi(name[i+len("/cryptoKeyVersions/"):])
	if err != nil || n < 1 {
		return ringName{}, "", 0, status.Errorf(codes.InvalidArgument, "Invalid key version number in %q.", name)
	}
	r, _, err := parseKey(name[:i])
	return r, name[:i], n, err
}

// ---- Storage ----

func load[T proto.Message](db *sql.DB, table, name string, out T) (bool, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM `+table+` WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, protojson.Unmarshal([]byte(spec), out)
}

func save(db *sql.DB, table, name string, m proto.Message) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(data))
	return err
}

type version struct {
	v        *kmspb.CryptoKeyVersion
	material []byte // unsealed; nil once destroyed
}

func (s *Service) loadVersionLocked(db *sql.DB, name string) (*version, error) {
	var spec string
	var sealed []byte
	err := db.QueryRow(`SELECT spec, material FROM kms_versions WHERE name = ?`, name).Scan(&spec, &sealed)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "%s not found.", name)
	}
	if err != nil {
		return nil, err
	}
	v := &kmspb.CryptoKeyVersion{}
	if err := protojson.Unmarshal([]byte(spec), v); err != nil {
		return nil, err
	}
	out := &version{v: v}
	if len(sealed) > 0 {
		if out.material, err = s.sealer.Open(sealed, name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) saveVersionLocked(db *sql.DB, key string, number int, ver *version) error {
	data, err := protojson.Marshal(ver.v)
	if err != nil {
		return err
	}
	var sealed []byte
	if ver.material != nil {
		sealed = s.sealer.Seal(ver.material, ver.v.Name)
	}
	_, err = db.Exec(`INSERT INTO kms_versions (name, key, number, spec, material) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, material = excluded.material`, ver.v.Name, key, number, string(data), sealed)
	return err
}

func (s *Service) versionsLocked(db *sql.DB, key string) ([]*version, error) {
	rows, err := db.Query(`SELECT name FROM kms_versions WHERE key = ? ORDER BY number`, key)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	var out []*version
	for _, n := range names {
		v, err := s.loadVersionLocked(db, n)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// keyLocked loads a key, after applying what time has done to it: versions
// past their scheduled destruction are destroyed, and a rotation that came
// due made a new primary version.
func (s *Service) keyLocked(name string) (*sql.DB, *kmspb.CryptoKey, error) {
	r, _, err := parseKey(name)
	if err != nil {
		return nil, nil, err
	}
	db, err := s.db(r.Project)
	if err != nil {
		return nil, nil, err
	}
	k := &kmspb.CryptoKey{}
	found, err := load(db, "kms_keys", name, k)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, status.Errorf(codes.NotFound, "%s not found.", name)
	}
	now := s.now()
	versions, err := s.versionsLocked(db, name)
	if err != nil {
		return nil, nil, err
	}
	for i, ver := range versions {
		if ver.v.State == kmspb.CryptoKeyVersion_DESTROY_SCHEDULED && !ver.v.GetDestroyTime().AsTime().After(now) {
			ver.v.State, ver.v.DestroyEventTime, ver.material = kmspb.CryptoKeyVersion_DESTROYED, ver.v.DestroyTime, nil
			if err := s.saveVersionLocked(db, name, i+1, ver); err != nil {
				return nil, nil, err
			}
		}
	}
	changed := false
	for k.NextRotationTime != nil && k.GetRotationPeriod() != nil && !k.NextRotationTime.AsTime().After(now) {
		due := k.NextRotationTime.AsTime()
		ver, err := s.newVersionLocked(db, k, len(versions)+1, due)
		if err != nil {
			return nil, nil, err
		}
		versions = append(versions, ver)
		k.Primary = ver.v
		k.NextRotationTime = timestamppb.New(due.Add(k.GetRotationPeriod().AsDuration()))
		changed = true
	}
	if k.Primary != nil {
		for _, ver := range versions {
			if ver.v.Name == k.Primary.Name {
				k.Primary = ver.v
			}
		}
	}
	if changed {
		if err := save(db, "kms_keys", name, k); err != nil {
			return nil, nil, err
		}
	}
	return db, k, nil
}

// newVersionLocked generates and stores a key's next version.
func (s *Service) newVersionLocked(db *sql.DB, k *kmspb.CryptoKey, number int, at time.Time) (*version, error) {
	a := k.GetVersionTemplate().GetAlgorithm()
	material, err := algorithms[a].generate()
	if err != nil {
		return nil, err
	}
	ver := &version{material: material, v: &kmspb.CryptoKeyVersion{
		Name: k.Name + "/cryptoKeyVersions/" + strconv.Itoa(number), State: kmspb.CryptoKeyVersion_ENABLED,
		ProtectionLevel: k.GetVersionTemplate().GetProtectionLevel(), Algorithm: a,
		CreateTime: timestamppb.New(at), GenerateTime: timestamppb.New(at),
	}}
	return ver, s.saveVersionLocked(db, k.Name, number, ver)
}

// ---- Key rings ----

func (s *Service) CreateKeyRing(_ context.Context, r *kmspb.CreateKeyRingRequest) (*kmspb.KeyRing, error) {
	if _, _, err := parseLocation(r.GetParent()); err != nil {
		return nil, err
	}
	name := r.GetParent() + "/keyRings/" + r.GetKeyRingId()
	n, err := parseRing(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if found, err := load(db, "kms_key_rings", name, &kmspb.KeyRing{}); err != nil {
		return nil, err
	} else if found {
		return nil, status.Errorf(codes.AlreadyExists, "KeyRing %s already exists.", name)
	}
	kr := &kmspb.KeyRing{Name: name, CreateTime: timestamppb.New(s.now())}
	return kr, save(db, "kms_key_rings", name, kr)
}

func (s *Service) GetKeyRing(_ context.Context, r *kmspb.GetKeyRingRequest) (*kmspb.KeyRing, error) {
	n, err := parseRing(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	kr := &kmspb.KeyRing{}
	if found, err := load(db, "kms_key_rings", r.GetName(), kr); err != nil {
		return nil, err
	} else if !found {
		return nil, status.Errorf(codes.NotFound, "KeyRing %s not found.", r.GetName())
	}
	return kr, nil
}

// page returns names after token, at most size of them, and the next token.
func page(names []string, size int32, token string) ([]string, string) {
	if size <= 0 || size > 1000 {
		size = 1000
	}
	start := sort.SearchStrings(names, token)
	if start < len(names) && names[start] == token {
		start++
	}
	end := min(len(names), start+int(size))
	next := ""
	if end < len(names) {
		next = names[end-1]
	}
	return names[start:end], next
}

func namesUnder(db *sql.DB, table, prefix string) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM `+table+` WHERE name > ? AND name < ? ORDER BY name`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		if !strings.Contains(n[len(prefix):], "/") {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

func (s *Service) ListKeyRings(_ context.Context, r *kmspb.ListKeyRingsRequest) (*kmspb.ListKeyRingsResponse, error) {
	project, _, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	names, err := namesUnder(db, "kms_key_rings", r.GetParent()+"/keyRings/")
	if err != nil {
		return nil, err
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &kmspb.ListKeyRingsResponse{NextPageToken: next, TotalSize: int32(len(names))}
	for _, n := range pg {
		kr := &kmspb.KeyRing{}
		load(db, "kms_key_rings", n, kr)
		out.KeyRings = append(out.KeyRings, kr)
	}
	return out, nil
}

// ---- Keys ----

func (s *Service) CreateCryptoKey(_ context.Context, r *kmspb.CreateCryptoKeyRequest) (*kmspb.CryptoKey, error) {
	ring, err := parseRing(r.GetParent())
	if err != nil {
		return nil, err
	}
	name := r.GetParent() + "/cryptoKeys/" + r.GetCryptoKeyId()
	if _, _, err := parseKey(name); err != nil {
		return nil, err
	}
	k := proto.Clone(r.GetCryptoKey()).(*kmspb.CryptoKey)
	if k == nil {
		k = &kmspb.CryptoKey{}
	}
	k.Name = name
	if err := fillKeyDefaults(k); err != nil {
		return nil, err
	}
	if k.ImportOnly && !r.GetSkipInitialVersionCreation() {
		return nil, status.Error(codes.InvalidArgument, "An import-only key has no generated versions: set skip_initial_version_creation, then import a version.")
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
	if found, err := load(db, "kms_keys", name, &kmspb.CryptoKey{}); err != nil {
		return nil, err
	} else if found {
		return nil, status.Errorf(codes.AlreadyExists, "CryptoKey %s already exists.", name)
	}
	now := s.now()
	k.CreateTime = timestamppb.New(now)
	k.Primary = nil
	startRotation(k, now)
	if !r.GetSkipInitialVersionCreation() {
		ver, err := s.newVersionLocked(db, k, 1, now)
		if err != nil {
			return nil, err
		}
		if k.Purpose == encrypt {
			k.Primary = ver.v
		}
	}
	return k, save(db, "kms_keys", name, k)
}

// fillKeyDefaults checks a key's purpose and algorithm, and fills Cloud
// KMS's defaults.
func fillKeyDefaults(k *kmspb.CryptoKey) error {
	switch k.Purpose {
	case encrypt, sign, decrypt, mac, rawEnc:
	case kmspb.CryptoKey_CRYPTO_KEY_PURPOSE_UNSPECIFIED:
		return status.Error(codes.InvalidArgument, "The key needs a purpose: ENCRYPT_DECRYPT, ASYMMETRIC_SIGN, ASYMMETRIC_DECRYPT, RAW_ENCRYPT_DECRYPT or MAC.")
	default:
		return status.Errorf(codes.Unimplemented, "gcp-local doesn't emulate %s keys.", k.Purpose)
	}
	if k.VersionTemplate == nil {
		k.VersionTemplate = &kmspb.CryptoKeyVersionTemplate{}
	}
	t := k.VersionTemplate
	if t.ProtectionLevel == kmspb.ProtectionLevel_PROTECTION_LEVEL_UNSPECIFIED {
		t.ProtectionLevel = kmspb.ProtectionLevel_SOFTWARE
	}
	if t.ProtectionLevel != kmspb.ProtectionLevel_SOFTWARE && t.ProtectionLevel != kmspb.ProtectionLevel_HSM {
		return status.Errorf(codes.Unimplemented, "gcp-local emulates SOFTWARE and HSM keys, not %s.", t.ProtectionLevel)
	}
	if t.Algorithm == kmspb.CryptoKeyVersion_CRYPTO_KEY_VERSION_ALGORITHM_UNSPECIFIED {
		if k.Purpose != encrypt {
			return status.Errorf(codes.InvalidArgument, "A %s key needs version_template.algorithm.", k.Purpose)
		}
		t.Algorithm = kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION
	}
	a, ok := algorithms[t.Algorithm]
	if !ok {
		return status.Errorf(codes.Unimplemented, "gcp-local doesn't emulate the %s algorithm.", t.Algorithm)
	}
	if a.purpose != k.Purpose {
		return status.Errorf(codes.InvalidArgument, "The %s algorithm isn't for %s keys.", t.Algorithm, k.Purpose)
	}
	if k.GetRotationPeriod() != nil {
		if k.Purpose != encrypt {
			return status.Error(codes.InvalidArgument, "Only ENCRYPT_DECRYPT keys rotate automatically.")
		}
		if k.GetRotationPeriod().AsDuration() < 24*time.Hour {
			return status.Errorf(codes.InvalidArgument, "rotation_period is %s: use at least a day.", k.GetRotationPeriod().AsDuration())
		}
	}
	if k.DestroyScheduledDuration == nil {
		k.DestroyScheduledDuration = durationpb.New(defaultDestroyDelay)
	}
	return nil
}

// startRotation sets when a rotating key first rotates, if it wasn't
// given: one period from now. A key that doesn't rotate has no next time.
func startRotation(k *kmspb.CryptoKey, now time.Time) {
	switch {
	case k.GetRotationPeriod() == nil:
		k.NextRotationTime = nil
	case k.NextRotationTime == nil:
		k.NextRotationTime = timestamppb.New(now.Add(k.GetRotationPeriod().AsDuration()))
	}
}

func (s *Service) GetCryptoKey(_ context.Context, r *kmspb.GetCryptoKeyRequest) (*kmspb.CryptoKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, err := s.keyLocked(r.GetName())
	return k, err
}

func (s *Service) ListCryptoKeys(_ context.Context, r *kmspb.ListCryptoKeysRequest) (*kmspb.ListCryptoKeysResponse, error) {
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
	names, err := namesUnder(db, "kms_keys", r.GetParent()+"/cryptoKeys/")
	if err != nil {
		return nil, err
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &kmspb.ListCryptoKeysResponse{NextPageToken: next, TotalSize: int32(len(names))}
	for _, n := range pg {
		_, k, err := s.keyLocked(n)
		if err != nil {
			return nil, err
		}
		out.CryptoKeys = append(out.CryptoKeys, k)
	}
	return out, nil
}

func (s *Service) UpdateCryptoKey(_ context.Context, r *kmspb.UpdateCryptoKeyRequest) (*kmspb.CryptoKey, error) {
	in := r.GetCryptoKey()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(k).(*kmspb.CryptoKey)
	if err := rest.ApplyMask(upd, in, r.GetUpdateMask().GetPaths(), "name", "purpose", "primary", "create_time",
		"import_only", "destroy_scheduled_duration", "version_template.protection_level", "crypto_key_backend"); err != nil {
		return nil, err
	}
	if err := fillKeyDefaults(upd); err != nil {
		return nil, err
	}
	startRotation(upd, s.now())
	return upd, save(db, "kms_keys", upd.Name, upd)
}

func (s *Service) UpdateCryptoKeyPrimaryVersion(_ context.Context, r *kmspb.UpdateCryptoKeyPrimaryVersionRequest) (*kmspb.CryptoKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	if k.Purpose != encrypt {
		return nil, status.Error(codes.FailedPrecondition, "Only ENCRYPT_DECRYPT keys have a primary version.")
	}
	ver, err := s.loadVersionLocked(db, k.Name+"/cryptoKeyVersions/"+r.GetCryptoKeyVersionId())
	if err != nil {
		return nil, err
	}
	if ver.v.State != kmspb.CryptoKeyVersion_ENABLED {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s: only an enabled version can be primary.", ver.v.Name, ver.v.State)
	}
	k.Primary = ver.v
	return k, save(db, "kms_keys", k.Name, k)
}

// DeleteCryptoKey deletes a key whose versions are all destroyed, as Cloud
// KMS allows.
func (s *Service) DeleteCryptoKey(_ context.Context, r *kmspb.DeleteCryptoKeyRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	versions, err := s.versionsLocked(db, k.Name)
	if err != nil {
		return nil, err
	}
	for _, v := range versions {
		if v.v.State != kmspb.CryptoKeyVersion_DESTROYED {
			return nil, status.Errorf(codes.FailedPrecondition, "%s still has version %s (%s): destroy every version first.", k.Name, v.v.Name, v.v.State)
		}
	}
	db.Exec(`DELETE FROM kms_versions WHERE key = ?`, k.Name)
	db.Exec(`DELETE FROM kms_keys WHERE name = ?`, k.Name)
	iampolicy.Delete(db, k.Name)
	return doneOperation(k.Name)
}

// doneOperation is a finished long-running operation with an empty
// response: KMS deletes at once.
func doneOperation(target string) (*longrunningpb.Operation, error) {
	resp, err := anypb.New(&emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	return &longrunningpb.Operation{Name: target + "/operations/" + strconv.FormatInt(time.Now().UnixNano(), 36), Done: true,
		Result: &longrunningpb.Operation_Response{Response: resp}}, nil
}

// ---- Versions ----

func (s *Service) CreateCryptoKeyVersion(_ context.Context, r *kmspb.CreateCryptoKeyVersionRequest) (*kmspb.CryptoKeyVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	if k.GetImportOnly() {
		return nil, status.Error(codes.FailedPrecondition, "The key is import-only.")
	}
	var n int
	db.QueryRow(`SELECT COALESCE(MAX(number), 0) FROM kms_versions WHERE key = ?`, k.Name).Scan(&n)
	ver, err := s.newVersionLocked(db, k, n+1, s.now())
	if err != nil {
		return nil, err
	}
	if err := s.adoptPrimaryLocked(db, k, ver); err != nil {
		return nil, err
	}
	return ver.v, nil
}

func (s *Service) versionFor(name string) (*sql.DB, *kmspb.CryptoKey, *version, int, error) {
	_, key, n, err := parseVersion(name)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	db, k, err := s.keyLocked(key)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	ver, err := s.loadVersionLocked(db, name)
	return db, k, ver, n, err
}

func (s *Service) GetCryptoKeyVersion(_ context.Context, r *kmspb.GetCryptoKeyVersionRequest) (*kmspb.CryptoKeyVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	return ver.v, nil
}

var stateInFilter = regexp.MustCompile(`state\s*[:=]\s*"?([A-Z_]+)"?`)

func (s *Service) ListCryptoKeyVersions(_ context.Context, r *kmspb.ListCryptoKeyVersionsRequest) (*kmspb.ListCryptoKeyVersionsResponse, error) {
	var states map[string]bool
	if f := r.GetFilter(); f != "" {
		states = map[string]bool{}
		for _, m := range stateInFilter.FindAllStringSubmatch(f, -1) {
			states[m[1]] = true
		}
		if len(states) == 0 {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid filter %q: gcp-local filters versions by state, like state:ENABLED OR state:DISABLED.", f)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	versions, err := s.versionsLocked(db, k.Name)
	if err != nil {
		return nil, err
	}
	var names []string
	byName := map[string]*kmspb.CryptoKeyVersion{}
	for _, v := range versions {
		if states == nil || states[v.v.State.String()] {
			names = append(names, v.v.Name)
			byName[v.v.Name] = v.v
		}
	}
	sort.Strings(names)
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &kmspb.ListCryptoKeyVersionsResponse{NextPageToken: next, TotalSize: int32(len(names))}
	for _, n := range pg {
		out.CryptoKeyVersions = append(out.CryptoKeyVersions, byName[n])
	}
	return out, nil
}

// UpdateCryptoKeyVersion enables or disables a version.
func (s *Service) UpdateCryptoKeyVersion(_ context.Context, r *kmspb.UpdateCryptoKeyVersionRequest) (*kmspb.CryptoKeyVersion, error) {
	in := r.GetCryptoKeyVersion()
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) != 1 || paths[0] != "state" {
		return nil, status.Error(codes.InvalidArgument, "Only state can be updated on a key version.")
	}
	if in.State != kmspb.CryptoKeyVersion_ENABLED && in.State != kmspb.CryptoKeyVersion_DISABLED {
		return nil, status.Errorf(codes.InvalidArgument, "A version's state can be set to ENABLED or DISABLED, not %s.", in.State)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, ver, n, err := s.versionFor(in.GetName())
	if err != nil {
		return nil, err
	}
	if ver.v.State != kmspb.CryptoKeyVersion_ENABLED && ver.v.State != kmspb.CryptoKeyVersion_DISABLED {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s: restore it first.", ver.v.Name, ver.v.State)
	}
	ver.v.State = in.State
	return ver.v, s.saveVersionLocked(db, k.Name, n, ver)
}

// DestroyCryptoKeyVersion schedules a version's destruction, after the
// key's destroy_scheduled_duration.
func (s *Service) DestroyCryptoKeyVersion(_ context.Context, r *kmspb.DestroyCryptoKeyVersionRequest) (*kmspb.CryptoKeyVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, ver, n, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	switch ver.v.State {
	case kmspb.CryptoKeyVersion_ENABLED, kmspb.CryptoKeyVersion_DISABLED:
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s already.", ver.v.Name, ver.v.State)
	}
	ver.v.State = kmspb.CryptoKeyVersion_DESTROY_SCHEDULED
	ver.v.DestroyTime = timestamppb.New(s.now().Add(k.GetDestroyScheduledDuration().AsDuration()))
	return ver.v, s.saveVersionLocked(db, k.Name, n, ver)
}

func (s *Service) RestoreCryptoKeyVersion(_ context.Context, r *kmspb.RestoreCryptoKeyVersionRequest) (*kmspb.CryptoKeyVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, ver, n, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if ver.v.State != kmspb.CryptoKeyVersion_DESTROY_SCHEDULED {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s: only a version scheduled for destruction can be restored.", ver.v.Name, ver.v.State)
	}
	ver.v.State, ver.v.DestroyTime = kmspb.CryptoKeyVersion_DISABLED, nil
	return ver.v, s.saveVersionLocked(db, k.Name, n, ver)
}

// ---- Cryptography ----

// usable checks that a version can be used for a purpose.
func usable(k *kmspb.CryptoKey, ver *version, purpose kmspb.CryptoKey_CryptoKeyPurpose) error {
	if k.Purpose != purpose {
		return status.Errorf(codes.FailedPrecondition, "%s is a %s key, not %s.", k.Name, k.Purpose, purpose)
	}
	if ver.v.State != kmspb.CryptoKeyVersion_ENABLED {
		return status.Errorf(codes.FailedPrecondition, "%s is %s.", ver.v.Name, ver.v.State)
	}
	return nil
}

// checkCRC checks an optional checksum a client sent; it reports whether
// one was sent.
func checkCRC(data []byte, sum *wrapperspb.Int64Value, field string) (bool, error) {
	if sum == nil {
		return false, nil
	}
	if crc(data) != sum.GetValue() {
		return false, status.Errorf(codes.InvalidArgument, "The %s checksum doesn't match: the request was corrupted in transit.", field)
	}
	return true, nil
}

func (s *Service) Encrypt(_ context.Context, r *kmspb.EncryptRequest) (*kmspb.EncryptResponse, error) {
	if len(r.GetPlaintext()) > maxData || len(r.GetAdditionalAuthenticatedData()) > maxData {
		return nil, status.Error(codes.InvalidArgument, "The plaintext and additional data can be at most 64 KiB each.")
	}
	okP, err := checkCRC(r.GetPlaintext(), r.GetPlaintextCrc32C(), "plaintext")
	if err != nil {
		return nil, err
	}
	okA, err := checkCRC(r.GetAdditionalAuthenticatedData(), r.GetAdditionalAuthenticatedDataCrc32C(), "additional data")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var k *kmspb.CryptoKey
	var ver *version
	var n int
	if strings.Contains(r.GetName(), "/cryptoKeyVersions/") {
		_, k, ver, n, err = s.versionFor(r.GetName())
	} else {
		var db *sql.DB
		db, k, err = s.keyLocked(r.GetName())
		if err == nil {
			if k.Primary == nil {
				return nil, status.Errorf(codes.FailedPrecondition, "%s has no primary version.", k.Name)
			}
			ver, err = s.loadVersionLocked(db, k.Primary.Name)
			_, _, n, _ = parseVersion(k.Primary.Name)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, encrypt); err != nil {
		return nil, err
	}
	ct, err := sealCiphertext(ver.material, uint32(n), r.GetPlaintext(), r.GetAdditionalAuthenticatedData())
	if err != nil {
		return nil, err
	}
	return &kmspb.EncryptResponse{Name: ver.v.Name, Ciphertext: ct, CiphertextCrc32C: wrapperspb.Int64(crc(ct)),
		VerifiedPlaintextCrc32C: okP, VerifiedAdditionalAuthenticatedDataCrc32C: okA, ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) Decrypt(_ context.Context, r *kmspb.DecryptRequest) (*kmspb.DecryptResponse, error) {
	if _, err := checkCRC(r.GetCiphertext(), r.GetCiphertextCrc32C(), "ciphertext"); err != nil {
		return nil, err
	}
	if _, err := checkCRC(r.GetAdditionalAuthenticatedData(), r.GetAdditionalAuthenticatedDataCrc32C(), "additional data"); err != nil {
		return nil, err
	}
	n, err := ciphertextVersion(r.GetCiphertext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Decryption failed: "+err.Error()+".")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, k, err := s.keyLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	ver, err := s.loadVersionLocked(db, fmt.Sprintf("%s/cryptoKeyVersions/%d", k.Name, n))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Decryption failed: "+errCiphertext.Error()+".")
	}
	if err := usable(k, ver, encrypt); err != nil {
		return nil, err
	}
	plain, err := openCiphertext(ver.material, r.GetCiphertext(), r.GetAdditionalAuthenticatedData())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Decryption failed: "+err.Error()+".")
	}
	return &kmspb.DecryptResponse{Plaintext: plain, PlaintextCrc32C: wrapperspb.Int64(crc(plain)),
		UsedPrimary: k.Primary != nil && k.Primary.Name == ver.v.Name, ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) GetPublicKey(_ context.Context, r *kmspb.GetPublicKeyRequest) (*kmspb.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if k.Purpose != sign && k.Purpose != decrypt {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is a %s key: it has no public key.", k.Name, k.Purpose)
	}
	if ver.v.State != kmspb.CryptoKeyVersion_ENABLED {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s.", ver.v.Name, ver.v.State)
	}
	if pq := algorithms[ver.v.Algorithm].pq; pq != nil {
		if f := r.GetPublicKeyFormat(); f != kmspb.PublicKey_PUBLIC_KEY_FORMAT_UNSPECIFIED && f != kmspb.PublicKey_NIST_PQC {
			return nil, status.Errorf(codes.InvalidArgument, "%s is a post-quantum key: its public key is only available as NIST_PQC.", ver.v.Algorithm)
		}
		raw, err := pq.public(ver.material)
		if err != nil {
			return nil, err
		}
		return &kmspb.PublicKey{Algorithm: ver.v.Algorithm, Name: ver.v.Name, ProtectionLevel: ver.v.ProtectionLevel,
			PublicKeyFormat: kmspb.PublicKey_NIST_PQC, PublicKey: &kmspb.ChecksummedData{Data: raw, Crc32CChecksum: wrapperspb.Int64(crc(raw))}}, nil
	}
	if r.GetPublicKeyFormat() == kmspb.PublicKey_NIST_PQC {
		return nil, status.Errorf(codes.InvalidArgument, "%s isn't a post-quantum key: its public key is PEM.", ver.v.Algorithm)
	}
	p, err := publicPEM(ver.material)
	if err != nil {
		return nil, err
	}
	return &kmspb.PublicKey{Pem: p, PemCrc32C: wrapperspb.Int64(crc([]byte(p))), Algorithm: ver.v.Algorithm, Name: ver.v.Name, ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) AsymmetricSign(_ context.Context, r *kmspb.AsymmetricSignRequest) (*kmspb.AsymmetricSignResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, sign); err != nil {
		return nil, err
	}
	a := algorithms[ver.v.Algorithm]
	var input []byte
	resp := &kmspb.AsymmetricSignResponse{Name: ver.v.Name, ProtectionLevel: ver.v.ProtectionLevel}
	switch {
	case a.pq != nil:
		if r.GetData() == nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s signs data, not a digest.", ver.v.Algorithm)
		}
		if resp.VerifiedDataCrc32C, err = checkCRC(r.GetData(), r.GetDataCrc32C(), "data"); err != nil {
			return nil, err
		}
		sig, err := a.pq.sign(ver.material, r.GetData())
		if err != nil {
			return nil, err
		}
		resp.Signature, resp.SignatureCrc32C = sig, wrapperspb.Int64(crc(sig))
		return resp, nil
	case ver.v.Algorithm == kmspb.CryptoKeyVersion_EC_SIGN_ED25519:
		if input = r.GetData(); input == nil {
			return nil, status.Error(codes.InvalidArgument, "An Ed25519 key signs data, not a digest.")
		}
		if resp.VerifiedDataCrc32C, err = checkCRC(input, r.GetDataCrc32C(), "data"); err != nil {
			return nil, err
		}
	case r.GetDigest() != nil:
		d := r.GetDigest()
		input = append(append(append([]byte{}, d.GetSha256()...), d.GetSha384()...), d.GetSha512()...)
		if len(input) != a.hash.Size() {
			return nil, status.Errorf(codes.InvalidArgument, "%s signs a %s digest of %d bytes; got %d bytes.", ver.v.Algorithm, a.hash, a.hash.Size(), len(input))
		}
		if resp.VerifiedDigestCrc32C, err = checkCRC(input, r.GetDigestCrc32C(), "digest"); err != nil {
			return nil, err
		}
	case r.GetData() != nil:
		if resp.VerifiedDataCrc32C, err = checkCRC(r.GetData(), r.GetDataCrc32C(), "data"); err != nil {
			return nil, err
		}
		h := hasher(a.hash)
		h.Write(r.GetData())
		input = h.Sum(nil)
	default:
		return nil, status.Error(codes.InvalidArgument, "The request needs a digest or data to sign.")
	}
	sig, err := signDigest(a, ver.material, input)
	if err != nil {
		return nil, err
	}
	resp.Signature, resp.SignatureCrc32C = sig, wrapperspb.Int64(crc(sig))
	return resp, nil
}

func (s *Service) AsymmetricDecrypt(_ context.Context, r *kmspb.AsymmetricDecryptRequest) (*kmspb.AsymmetricDecryptResponse, error) {
	okC, err := checkCRC(r.GetCiphertext(), r.GetCiphertextCrc32C(), "ciphertext")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, decrypt); err != nil {
		return nil, err
	}
	plain, err := decryptOAEP(algorithms[ver.v.Algorithm], ver.material, r.GetCiphertext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Decryption failed: the ciphertext is invalid, or wasn't made with this key's public key.")
	}
	return &kmspb.AsymmetricDecryptResponse{Plaintext: plain, PlaintextCrc32C: wrapperspb.Int64(crc(plain)),
		VerifiedCiphertextCrc32C: okC, ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) MacSign(_ context.Context, r *kmspb.MacSignRequest) (*kmspb.MacSignResponse, error) {
	okD, err := checkCRC(r.GetData(), r.GetDataCrc32C(), "data")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, mac); err != nil {
		return nil, err
	}
	m := macSign(algorithms[ver.v.Algorithm], ver.material, r.GetData())
	return &kmspb.MacSignResponse{Name: ver.v.Name, Mac: m, MacCrc32C: wrapperspb.Int64(crc(m)), VerifiedDataCrc32C: okD, ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) MacVerify(_ context.Context, r *kmspb.MacVerifyRequest) (*kmspb.MacVerifyResponse, error) {
	okD, err := checkCRC(r.GetData(), r.GetDataCrc32C(), "data")
	if err != nil {
		return nil, err
	}
	okM, err := checkCRC(r.GetMac(), r.GetMacCrc32C(), "MAC")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, mac); err != nil {
		return nil, err
	}
	want := macSign(algorithms[ver.v.Algorithm], ver.material, r.GetData())
	ok := hmac.Equal(want, r.GetMac())
	return &kmspb.MacVerifyResponse{Name: ver.v.Name, Success: ok, VerifiedDataCrc32C: okD, VerifiedMacCrc32C: okM,
		VerifiedSuccessIntegrity: true, ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) GenerateRandomBytes(_ context.Context, r *kmspb.GenerateRandomBytesRequest) (*kmspb.GenerateRandomBytesResponse, error) {
	if _, _, err := parseLocation(r.GetLocation()); err != nil {
		return nil, err
	}
	if r.GetLengthBytes() < 8 || r.GetLengthBytes() > 1024 {
		return nil, status.Errorf(codes.InvalidArgument, "length_bytes is %d: use 8 to 1024.", r.GetLengthBytes())
	}
	b := make([]byte, r.GetLengthBytes())
	rand.Read(b)
	return &kmspb.GenerateRandomBytesResponse{Data: b, DataCrc32C: wrapperspb.Int64(crc(b))}, nil
}

// ---- IAM ----

func (s *Service) policyDB(resource string) (*sql.DB, error) {
	if strings.Contains(resource, "/cryptoKeys/") {
		db, _, err := s.keyLocked(resource)
		return db, err
	}
	n, err := parseRing(resource)
	if err != nil {
		return nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if found, err := load(db, "kms_key_rings", resource, &kmspb.KeyRing{}); err != nil {
		return nil, err
	} else if !found {
		return nil, status.Errorf(codes.NotFound, "KeyRing %s not found.", resource)
	}
	return db, nil
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

// KeySummary describes a key for the console.
type KeySummary struct {
	Ring, ID, Location, Purpose, Algorithm, Primary string
	Versions                                        int
	NextRotation                                    time.Time
}

// Summaries lists a project's keys.
func (s *Service) Summaries(project string) []KeySummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil
	}
	rows, err := db.Query(`SELECT name FROM kms_keys ORDER BY name`)
	if err != nil {
		return nil
	}
	var names []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	var out []KeySummary
	for _, n := range names {
		_, k, err := s.keyLocked(n)
		if err != nil {
			continue
		}
		ring, id, _ := parseKey(n)
		sum := KeySummary{Ring: ring.Ring, ID: id, Location: ring.Location, Purpose: strings.ToLower(strings.ReplaceAll(k.Purpose.String(), "_", " ")),
			Algorithm: k.GetVersionTemplate().GetAlgorithm().String()}
		if k.Primary != nil {
			sum.Primary = k.Primary.Name[strings.LastIndex(k.Primary.Name, "/")+1:]
		}
		if k.NextRotationTime != nil {
			sum.NextRotation = k.NextRotationTime.AsTime()
		}
		db.QueryRow(`SELECT COUNT(*) FROM kms_versions WHERE key = ? AND material IS NOT NULL`, n).Scan(&sum.Versions)
		out = append(out, sum)
	}
	return out
}

// noImportJobDelete answers DELETE on an import job the way Google does.
type noImportJobDelete struct{}

func (noImportJobDelete) GetImportJob(context.Context, *kmspb.GetImportJobRequest) (*kmspb.ImportJob, error) {
	return nil, status.Error(codes.NotFound, "Method not found.")
}

// Package secretmanager emulates Secret Manager. One implementation of the
// SecretManagerService gRPC service answers both the client library (gRPC)
// and REST clients like Terraform (transcoded by pkg/rest), on one port.
// Secret values are encrypted at rest with AES-256-GCM.
package secretmanager

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"local-stack/pkg/iampolicy"
	"local-stack/pkg/localstack"
	"local-stack/pkg/rest"
)

const serviceName = "secretmanager"

// KeyFile is the encryption key for secret values, in the state directory.
const KeyFile = "secretmanager.key"

// migrations is the Secret Manager schema. Append new steps; never edit old
// ones. Specs are the API resources as protojson; payload is the encrypted
// value, NULL once the version is destroyed.
var migrations = []string{`
CREATE TABLE sm_secrets (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE sm_versions (
	secret  TEXT NOT NULL,
	number  INTEGER NOT NULL,
	spec    TEXT NOT NULL,
	payload BLOB,
	PRIMARY KEY (secret, number)
);
`}

// Service is the Secret Manager emulator.
type Service struct {
	secretmanagerpb.UnimplementedSecretManagerServiceServer

	stateDir string
	now      func() time.Time
	sealer   *sealer

	mu  sync.Mutex
	dbs map[string]*sql.DB
}

// Open starts the service on stateDir. The encryption key is read from
// stateDir/secretmanager.key, created on first use. now is the clock; nil
// means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	key, err := loadKey(filepath.Join(stateDir, KeyFile))
	if err != nil {
		return nil, err
	}
	sl, err := newSealer(key)
	if err != nil {
		return nil, err
	}
	return &Service{stateDir: stateDir, now: now, sealer: sl, dbs: map[string]*sql.DB{}}, nil
}

func loadKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key = make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	// O_EXCL: if another process created the key first, use theirs.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, err
	}
	return key, f.Close()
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
	return errors.Join(errs...)
}

// Handler serves the API on one port: gRPC and REST under /v1/. The HTTP
// server must accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	secretmanagerpb.RegisterSecretManagerServiceServer(g, s)
	r := &rest.Handler{}
	if err := r.Register(secretmanagerpb.File_google_cloud_secretmanager_v1_service_proto.Services().ByName("SecretManagerService"), s); err != nil {
		return nil, err
	}
	return rest.Mux(g, r), nil
}

// db returns a project's database, opening and migrating it on first use.
// Callers hold s.mu.
func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := localstack.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := localstack.Migrate(db, serviceName, migrations); err != nil {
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

// etag is a resource's etag: a hash of its contents (etag aside), so it
// changes exactly when the resource does.
func etag(m proto.Message) string {
	c := proto.Clone(m)
	c.ProtoReflect().Clear(c.ProtoReflect().Descriptor().Fields().ByName("etag"))
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:7]) + `"`
}

func secretNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Secret [%s] not found.", name)
}

func versionNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Secret version [%s] not found.", name)
}

// ---- Secrets ----

// loadSecret reads a secret. Callers hold s.mu.
func (s *Service) loadSecret(name string) (*sql.DB, *secretmanagerpb.Secret, error) {
	sn, err := parseSecretName(name)
	if err != nil {
		return nil, nil, err
	}
	db, err := s.db(sn.Project)
	if err != nil {
		return nil, nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM sm_secrets WHERE name = ?`, sn.String()).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, nil, secretNotFound(sn.String())
	}
	if err != nil {
		return nil, nil, err
	}
	var sec secretmanagerpb.Secret
	if err := protojson.Unmarshal([]byte(spec), &sec); err != nil {
		return nil, nil, err
	}
	return db, &sec, nil
}

func saveSpec(db *sql.DB, query string, m proto.Message, args ...any) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(query, append([]any{string(data)}, args...)...)
	return err
}

func (s *Service) CreateSecret(_ context.Context, r *secretmanagerpb.CreateSecretRequest) (*secretmanagerpb.Secret, error) {
	project, err := parseProject(r.GetParent())
	if err != nil {
		return nil, err
	}
	sn, err := parseSecretName("projects/" + project + "/secrets/" + r.GetSecretId())
	if err != nil {
		return nil, err
	}
	in := r.GetSecret()
	if in.GetReplication().GetReplication() == nil {
		return nil, status.Error(codes.InvalidArgument, "The secret needs a replication policy: automatic or user_managed.")
	}
	sec := proto.Clone(in).(*secretmanagerpb.Secret)
	if sec == nil {
		sec = &secretmanagerpb.Secret{}
	}
	sec.Name = sn.String()
	sec.CreateTime = timestamppb.New(s.now())
	s.applyTTL(sec)
	if err := validateAliases(sec.VersionAliases, 0); err != nil {
		return nil, err
	}
	sec.Etag = etag(sec)

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	data, err := protojson.Marshal(sec)
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`INSERT INTO sm_secrets (name, spec) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`, sec.Name, string(data))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Secret [%s] already exists.", sec.Name)
	}
	return sec, nil
}

// applyTTL turns the input-only ttl into expire_time, as the API does.
// Expiry is recorded but not acted on: secrets don't expire in local-stack.
func (s *Service) applyTTL(sec *secretmanagerpb.Secret) {
	if ttl := sec.GetTtl(); ttl != nil {
		sec.Expiration = &secretmanagerpb.Secret_ExpireTime{ExpireTime: timestamppb.New(s.now().Add(ttl.AsDuration()))}
	}
}

// validateAliases checks that aliases point at existing versions (up to
// latest; skipped when latest is 0, for a new secret, which must have none).
func validateAliases(aliases map[string]int64, latest int64) error {
	for alias, n := range aliases {
		if alias == "latest" || !secretIDPattern.MatchString(alias) {
			return status.Errorf(codes.InvalidArgument, "Invalid version alias %q.", alias)
		}
		if n < 1 || n > latest {
			return status.Errorf(codes.InvalidArgument, "Version alias %q points at version %d, which doesn't exist.", alias, n)
		}
	}
	return nil
}

func (s *Service) GetSecret(_ context.Context, r *secretmanagerpb.GetSecretRequest) (*secretmanagerpb.Secret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, sec, err := s.loadSecret(r.GetName())
	return sec, err
}

func (s *Service) ListSecrets(_ context.Context, r *secretmanagerpb.ListSecretsRequest) (*secretmanagerpb.ListSecretsResponse, error) {
	project, err := parseProject(r.GetParent())
	if err != nil {
		return nil, err
	}
	if r.GetFilter() != "" {
		return nil, status.Error(codes.Unimplemented, "local-stack doesn't emulate filters on ListSecrets.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	size := r.GetPageSize()
	if size <= 0 || size > 25000 {
		size = 25000
	}
	rows, err := db.Query(`SELECT name, spec FROM sm_secrets WHERE name > ? ORDER BY name LIMIT ?`, r.GetPageToken(), size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &secretmanagerpb.ListSecretsResponse{}
	var last string
	for rows.Next() {
		var name, spec string
		if err := rows.Scan(&name, &spec); err != nil {
			return nil, err
		}
		if int32(len(res.Secrets)) == size {
			res.NextPageToken = last
			break
		}
		var sec secretmanagerpb.Secret
		if err := protojson.Unmarshal([]byte(spec), &sec); err != nil {
			return nil, err
		}
		res.Secrets = append(res.Secrets, &sec)
		last = name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return res, db.QueryRow(`SELECT COUNT(*) FROM sm_secrets`).Scan(&res.TotalSize)
}

func (s *Service) UpdateSecret(_ context.Context, r *secretmanagerpb.UpdateSecretRequest) (*secretmanagerpb.Secret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.loadSecret(r.GetSecret().GetName())
	if err != nil {
		return nil, err
	}
	if e := r.GetSecret().GetEtag(); e != "" && e != cur.Etag {
		return nil, status.Error(codes.Aborted, "The secret changed since it was read (etag mismatch). Read it again and retry.")
	}
	next := proto.Clone(cur).(*secretmanagerpb.Secret)
	if err := rest.ApplyMask(next, r.GetSecret(), r.GetUpdateMask().GetPaths(), "name", "create_time", "replication", "etag"); err != nil {
		return nil, err
	}
	s.applyTTL(next)
	latest, err := latestVersion(db, next.Name)
	if err != nil {
		return nil, err
	}
	if err := validateAliases(next.VersionAliases, latest); err != nil {
		return nil, err
	}
	next.Etag = etag(next)
	if err := saveSpec(db, `UPDATE sm_secrets SET spec = ? WHERE name = ?`, next, next.Name); err != nil {
		return nil, err
	}
	return next, nil
}

func (s *Service) DeleteSecret(_ context.Context, r *secretmanagerpb.DeleteSecretRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.loadSecret(r.GetName())
	if err != nil {
		return nil, err
	}
	if e := r.GetEtag(); e != "" && e != cur.Etag {
		return nil, status.Error(codes.Aborted, "The secret changed since it was read (etag mismatch). Read it again and retry.")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM sm_secrets WHERE name = ?`,
		`DELETE FROM sm_versions WHERE secret = ?`,
		`DELETE FROM iam_policies WHERE resource = ?`,
	} {
		if _, err := tx.Exec(q, cur.Name); err != nil {
			return nil, err
		}
	}
	return &emptypb.Empty{}, tx.Commit()
}

// ---- Versions ----

func latestVersion(db *sql.DB, secret string) (int64, error) {
	var n int64
	err := db.QueryRow(`SELECT COALESCE(MAX(number), 0) FROM sm_versions WHERE secret = ?`, secret).Scan(&n)
	return n, err
}

func versionName(secret string, n int64) string {
	return secret + "/versions/" + strconv.FormatInt(n, 10)
}

func (s *Service) AddSecretVersion(_ context.Context, r *secretmanagerpb.AddSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	if err := checkPayload(r.GetPayload().GetData(), r.GetPayload().DataCrc32C); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sec, err := s.loadSecret(r.GetParent())
	if err != nil {
		return nil, err
	}
	latest, err := latestVersion(db, sec.Name)
	if err != nil {
		return nil, err
	}
	n := latest + 1
	v := &secretmanagerpb.SecretVersion{
		Name:                           versionName(sec.Name, n),
		CreateTime:                     timestamppb.New(s.now()),
		State:                          secretmanagerpb.SecretVersion_ENABLED,
		ClientSpecifiedPayloadChecksum: r.GetPayload().DataCrc32C != nil,
		ReplicationStatus:              replicationStatus(sec.GetReplication()),
	}
	v.Etag = etag(v)
	sealed := s.sealer.seal(r.GetPayload().GetData(), v.Name)
	if err := saveSpec(db, `INSERT INTO sm_versions (spec, secret, number, payload) VALUES (?, ?, ?, ?)`, v, sec.Name, n, sealed); err != nil {
		return nil, err
	}
	return v, nil
}

// replicationStatus mirrors the secret's replication policy, as a version's
// replication_status does.
func replicationStatus(rep *secretmanagerpb.Replication) *secretmanagerpb.ReplicationStatus {
	if um := rep.GetUserManaged(); um != nil {
		var replicas []*secretmanagerpb.ReplicationStatus_UserManagedStatus_ReplicaStatus
		for _, r := range um.Replicas {
			replicas = append(replicas, &secretmanagerpb.ReplicationStatus_UserManagedStatus_ReplicaStatus{Location: r.Location})
		}
		return &secretmanagerpb.ReplicationStatus{ReplicationStatus: &secretmanagerpb.ReplicationStatus_UserManaged{
			UserManaged: &secretmanagerpb.ReplicationStatus_UserManagedStatus{Replicas: replicas}}}
	}
	return &secretmanagerpb.ReplicationStatus{ReplicationStatus: &secretmanagerpb.ReplicationStatus_Automatic{
		Automatic: &secretmanagerpb.ReplicationStatus_AutomaticStatus{}}}
}

// loadVersion resolves and reads a version. Callers hold s.mu.
func (s *Service) loadVersion(name string) (*sql.DB, *secretmanagerpb.SecretVersion, []byte, error) {
	sn, ref, err := parseVersionName(name)
	if err != nil {
		return nil, nil, nil, err
	}
	db, sec, err := s.loadSecret(sn.String())
	if err != nil {
		return nil, nil, nil, err
	}
	latest, err := latestVersion(db, sec.Name)
	if err != nil {
		return nil, nil, nil, err
	}
	n, err := resolveVersion(ref, latest, sec.VersionAliases)
	if err != nil {
		return nil, nil, nil, err
	}
	var spec string
	var payload []byte
	err = db.QueryRow(`SELECT spec, payload FROM sm_versions WHERE secret = ? AND number = ?`, sec.Name, n).Scan(&spec, &payload)
	if err == sql.ErrNoRows {
		return nil, nil, nil, versionNotFound(versionName(sec.Name, n))
	}
	if err != nil {
		return nil, nil, nil, err
	}
	var v secretmanagerpb.SecretVersion
	if err := protojson.Unmarshal([]byte(spec), &v); err != nil {
		return nil, nil, nil, err
	}
	return db, &v, payload, nil
}

func (s *Service) GetSecretVersion(_ context.Context, r *secretmanagerpb.GetSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, v, _, err := s.loadVersion(r.GetName())
	return v, err
}

func (s *Service) ListSecretVersions(_ context.Context, r *secretmanagerpb.ListSecretVersionsRequest) (*secretmanagerpb.ListSecretVersionsResponse, error) {
	if r.GetFilter() != "" {
		return nil, status.Error(codes.Unimplemented, "local-stack doesn't emulate filters on ListSecretVersions.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sec, err := s.loadSecret(r.GetParent())
	if err != nil {
		return nil, err
	}
	size := r.GetPageSize()
	if size <= 0 || size > 25000 {
		size = 25000
	}
	before := int64(1 << 62)
	if t := r.GetPageToken(); t != "" {
		if before, err = strconv.ParseInt(t, 10, 64); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid page token %q.", t)
		}
	}
	// Newest first.
	rows, err := db.Query(`SELECT number, spec FROM sm_versions WHERE secret = ? AND number < ? ORDER BY number DESC LIMIT ?`, sec.Name, before, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &secretmanagerpb.ListSecretVersionsResponse{}
	var last int64
	for rows.Next() {
		var n int64
		var spec string
		if err := rows.Scan(&n, &spec); err != nil {
			return nil, err
		}
		if int32(len(res.Versions)) == size {
			res.NextPageToken = strconv.FormatInt(last, 10)
			break
		}
		var v secretmanagerpb.SecretVersion
		if err := protojson.Unmarshal([]byte(spec), &v); err != nil {
			return nil, err
		}
		res.Versions = append(res.Versions, &v)
		last = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return res, db.QueryRow(`SELECT COUNT(*) FROM sm_versions WHERE secret = ?`, sec.Name).Scan(&res.TotalSize)
}

func (s *Service) AccessSecretVersion(_ context.Context, r *secretmanagerpb.AccessSecretVersionRequest) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, v, sealed, err := s.loadVersion(r.GetName())
	if err != nil {
		return nil, err
	}
	if v.State != secretmanagerpb.SecretVersion_ENABLED {
		return nil, status.Errorf(codes.FailedPrecondition, "Secret version [%s] is %s, so it can't be accessed.", v.Name, v.State)
	}
	data, err := s.sealer.open(sealed, v.Name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	crc := crc32c(data)
	return &secretmanagerpb.AccessSecretVersionResponse{
		Name:    v.Name,
		Payload: &secretmanagerpb.SecretPayload{Data: data, DataCrc32C: &crc},
	}, nil
}

// setState moves a version to another state. Destroying wipes the value.
func (s *Service) setState(name, wantEtag string, to secretmanagerpb.SecretVersion_State) (*secretmanagerpb.SecretVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, v, payload, err := s.loadVersion(name)
	if err != nil {
		return nil, err
	}
	if wantEtag != "" && wantEtag != v.Etag {
		return nil, status.Error(codes.Aborted, "The secret version changed since it was read (etag mismatch). Read it again and retry.")
	}
	if v.State == secretmanagerpb.SecretVersion_DESTROYED {
		return nil, status.Errorf(codes.FailedPrecondition, "Secret version [%s] is destroyed, so its state can't change.", v.Name)
	}
	v.State = to
	if to == secretmanagerpb.SecretVersion_DESTROYED {
		v.DestroyTime = timestamppb.New(s.now())
		payload = nil
	}
	v.Etag = etag(v)
	n, _ := strconv.ParseInt(v.Name[strings.LastIndex(v.Name, "/")+1:], 10, 64)
	secret := v.Name[:strings.LastIndex(v.Name, "/versions/")]
	if err := saveSpec(db, `UPDATE sm_versions SET spec = ?, payload = ? WHERE secret = ? AND number = ?`, v, payload, secret, n); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Service) DisableSecretVersion(_ context.Context, r *secretmanagerpb.DisableSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	return s.setState(r.GetName(), r.GetEtag(), secretmanagerpb.SecretVersion_DISABLED)
}

func (s *Service) EnableSecretVersion(_ context.Context, r *secretmanagerpb.EnableSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	return s.setState(r.GetName(), r.GetEtag(), secretmanagerpb.SecretVersion_ENABLED)
}

func (s *Service) DestroySecretVersion(_ context.Context, r *secretmanagerpb.DestroySecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	return s.setState(r.GetName(), r.GetEtag(), secretmanagerpb.SecretVersion_DESTROYED)
}

// ---- IAM ----

func (s *Service) policyDB(resource string) (*sql.DB, string, error) {
	db, sec, err := s.loadSecret(resource)
	if err != nil {
		return nil, "", err
	}
	return db, sec.Name, nil
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, name, nil)
}

func (s *Service) SetIamPolicy(_ context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Set(db, name, r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(_ context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, _, err := s.policyDB(r.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Test(r.GetPermissions()), nil
}

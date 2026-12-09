// Package secretmanager emulates Secret Manager. One implementation of the
// SecretManagerService gRPC service answers both the client library (gRPC)
// and REST clients like Terraform (transcoded by pkg/gcp/rest), on one port.
// Global and regional secrets are the same service: a regional endpoint
// (secretmanager.LOCATION.rep.googleapis.com) takes the same calls on names
// that carry a location. Secret values are encrypted at rest with AES-256-GCM.
package secretmanager

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
	"github.com/6cclab/stackyard/pkg/seal"
)

const serviceName = "secretmanager"

// KeyFile is the encryption key for secret values, in the state directory.
const KeyFile = "secretmanager.key"

// migrations is the Secret Manager schema. Append new steps; never edit old
// ones. Specs are the API resources as protojson; payload is the encrypted
// value, NULL once the version is destroyed. The *_at columns hold the unix
// time something is due (expiry, rotation, scheduled destruction), so the
// service finds due work without reading every spec.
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
`, `
ALTER TABLE sm_secrets ADD COLUMN expire_at INTEGER;
ALTER TABLE sm_secrets ADD COLUMN rotate_at INTEGER;
ALTER TABLE sm_versions ADD COLUMN destroy_at INTEGER;
`}

// Publisher publishes Pub/Sub messages: gcp-local's Pub/Sub.
type Publisher interface {
	Publish(context.Context, *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error)
}

// Service is the Secret Manager emulator.
type Service struct {
	secretmanagerpb.UnimplementedSecretManagerServiceServer

	stateDir string
	now      func() time.Time
	sealer   *seal.Sealer

	mu      sync.Mutex
	dbs     map[string]*sql.DB
	pub     Publisher
	numbers bool

	quit chan struct{}
	wg   sync.WaitGroup
}

// Open starts the service on stateDir. The encryption key is read from
// stateDir/secretmanager.key, created on first use. now is the clock; nil
// means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	sl, err := seal.FromFile(filepath.Join(stateDir, KeyFile))
	if err != nil {
		return nil, err
	}
	return &Service{stateDir: stateDir, now: now, sealer: sl, dbs: map[string]*sql.DB{}, quit: make(chan struct{})}, nil
}

// SetPublisher sets where secret notifications (the topics of a secret) are
// published. Nil, the default, sends none.
func (s *Service) SetPublisher(p Publisher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pub = p
}

// SetProjectNumbers makes the names the API returns carry the project's
// number (projects/123456789012/secrets/s), as Secret Manager's do. Requests
// take the ID or the number either way. The default is IDs.
func (s *Service) SetProjectNumbers(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.numbers = on
}

// Start runs the service's clock: once a second it carries out what is due,
// as Tick does. Tests don't start it; they step their clock and call Tick.
func (s *Service) Start() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.quit:
				return
			case <-t.C:
				s.Tick()
			}
		}
	}()
}

// Close stops the clock and closes the databases.
func (s *Service) Close() error {
	select {
	case <-s.quit:
	default:
		close(s.quit)
	}
	s.wg.Wait()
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
	g := rest.NewGRPCServer()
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
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, serviceName, migrations); err != nil {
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

// ---- Names ----

// resolve turns the project in a name (an ID or a number) into the ID the
// service keeps it under.
func (s *Service) resolve(sn secretName) (secretName, error) {
	project, ok := gcplocal.ResolveProject(s.stateDir, sn.Project)
	if !ok {
		return sn, status.Errorf(codes.NotFound, "Project %s not found.", sn.Project)
	}
	sn.Project = project
	return sn, nil
}

// outName puts the project's number in a resource name, when the service
// returns numbers.
func (s *Service) outName(name string) string {
	if !s.numbers {
		return name
	}
	id, tail, ok := strings.Cut(strings.TrimPrefix(name, "projects/"), "/")
	if !ok || !strings.HasPrefix(name, "projects/") {
		return name
	}
	return "projects/" + gcplocal.ProjectNumber(id) + "/" + tail
}

func (s *Service) outSecret(sec *secretmanagerpb.Secret) *secretmanagerpb.Secret {
	if sec == nil || !s.numbers {
		return sec
	}
	out := proto.Clone(sec).(*secretmanagerpb.Secret)
	out.Name = s.outName(out.Name)
	return out
}

func (s *Service) outVersion(v *secretmanagerpb.SecretVersion) *secretmanagerpb.SecretVersion {
	if v == nil || !s.numbers {
		return v
	}
	out := proto.Clone(v).(*secretmanagerpb.SecretVersion)
	out.Name = s.outName(out.Name)
	return out
}

// ---- Secrets ----

// loadSecret reads a secret, after carrying out what's due in its project.
// Callers hold s.mu.
func (s *Service) loadSecret(name string) (*sql.DB, *secretmanagerpb.Secret, error) {
	sn, err := parseSecretName(name)
	if err != nil {
		return nil, nil, err
	}
	if sn, err = s.resolve(sn); err != nil {
		return nil, nil, err
	}
	db, err := s.db(sn.Project)
	if err != nil {
		return nil, nil, err
	}
	if err := s.sweep(db); err != nil {
		return nil, nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM sm_secrets WHERE name = ?`, sn.String()).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, nil, secretNotFound(name)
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

// dueTimes are the unix times a secret expires and is next rotated, or nil.
func dueTimes(sec *secretmanagerpb.Secret) (expire, rotate any) {
	if t := sec.GetExpireTime(); t != nil {
		expire = t.AsTime().Unix()
	}
	if t := sec.GetRotation().GetNextRotationTime(); t != nil {
		rotate = t.AsTime().Unix()
	}
	return expire, rotate
}

func (s *Service) CreateSecret(_ context.Context, r *secretmanagerpb.CreateSecretRequest) (*secretmanagerpb.Secret, error) {
	project, location, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	sn := secretName{Project: project, Location: location, ID: r.GetSecretId()}
	if _, err := parseSecretName(sn.String()); err != nil {
		return nil, err
	}
	if sn, err = s.resolve(sn); err != nil {
		return nil, err
	}
	sec := &secretmanagerpb.Secret{}
	if in := r.GetSecret(); in != nil {
		sec = proto.Clone(in).(*secretmanagerpb.Secret)
	}
	if err := validateSecret(sec, location != ""); err != nil {
		return nil, err
	}
	sec.Name = sn.String()
	sec.CreateTime = timestamppb.New(s.now())
	if err := s.applyTTL(sec); err != nil {
		return nil, err
	}
	if t := sec.GetExpireTime(); t != nil && !t.AsTime().After(s.now()) {
		return nil, status.Error(codes.InvalidArgument, "expire_time must be in the future.")
	}
	if t := sec.GetRotation().GetNextRotationTime(); t != nil && !t.AsTime().After(s.now()) {
		return nil, status.Error(codes.InvalidArgument, "rotation.next_rotation_time must be in the future.")
	}
	if err := validateAliases(sec.VersionAliases, 0); err != nil {
		return nil, err
	}
	sec.Etag = etag(sec)

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(sn.Project)
	if err != nil {
		return nil, err
	}
	if err := s.sweep(db); err != nil {
		return nil, err
	}
	data, err := protojson.Marshal(sec)
	if err != nil {
		return nil, err
	}
	expire, rotate := dueTimes(sec)
	res, err := db.Exec(`INSERT INTO sm_secrets (name, spec, expire_at, rotate_at) VALUES (?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
		sec.Name, string(data), expire, rotate)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Secret [%s] already exists.", s.outName(sec.Name))
	}
	s.emit(sec, "SECRET_CREATE", nil, nil)
	return s.outSecret(sec), nil
}

// applyTTL turns the input-only ttl into expire_time, as the API does.
func (s *Service) applyTTL(sec *secretmanagerpb.Secret) error {
	if ttl := sec.GetTtl(); ttl != nil {
		if ttl.AsDuration() <= 0 {
			return status.Error(codes.InvalidArgument, "ttl must be a positive duration.")
		}
		sec.Expiration = &secretmanagerpb.Secret_ExpireTime{ExpireTime: timestamppb.New(s.now().Add(ttl.AsDuration()))}
	}
	return nil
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
	return s.outSecret(sec), err
}

// secretFields lets a filter read a secret.
type secretFields struct {
	sec  *secretmanagerpb.Secret
	name string
}

func tsValue(t *timestamppb.Timestamp) (Value, bool) {
	return Value{Kind: Timestamp, T: t.AsTime()}, t != nil
}

func (f secretFields) Field(path string) (Value, bool) {
	sec := f.sec
	str := func(s string, set bool) (Value, bool) { return Value{S: s}, set }
	switch path {
	case "name":
		return str(f.name, true)
	case "etag":
		return str(sec.Etag, sec.Etag != "")
	case "create_time":
		return tsValue(sec.CreateTime)
	case "expire_time":
		return tsValue(sec.GetExpireTime())
	case "rotation.next_rotation_time":
		return tsValue(sec.GetRotation().GetNextRotationTime())
	case "rotation.rotation_period":
		p := sec.GetRotation().GetRotationPeriod()
		return Value{Kind: Duration, D: p.AsDuration()}, p != nil
	case "version_destroy_ttl":
		p := sec.GetVersionDestroyTtl()
		return Value{Kind: Duration, D: p.AsDuration()}, p != nil
	case "topics.name":
		var names []string
		for _, t := range sec.Topics {
			names = append(names, t.Name)
		}
		return str(strings.Join(names, " "), len(names) > 0)
	case "replication.automatic":
		return str("", sec.GetReplication().GetAutomatic() != nil)
	case "replication.user_managed":
		return str("", sec.GetReplication().GetUserManaged() != nil)
	}
	key := path[strings.Index(path, ".")+1:]
	switch {
	case strings.HasPrefix(path, "labels."):
		v, ok := sec.Labels[key]
		return str(v, ok)
	case strings.HasPrefix(path, "annotations."):
		v, ok := sec.Annotations[key]
		return str(v, ok)
	case strings.HasPrefix(path, "tags."):
		v, ok := sec.Tags[key]
		return str(v, ok)
	case strings.HasPrefix(path, "version_aliases."):
		v, ok := sec.VersionAliases[key]
		return str(strconv.FormatInt(v, 10), ok)
	}
	return Value{}, false
}

func (s *Service) ListSecrets(_ context.Context, r *secretmanagerpb.ListSecretsRequest) (*secretmanagerpb.ListSecretsResponse, error) {
	project, location, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	filter, err := ParseFilter(r.GetFilter(), SecretSchema)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	sn, err := s.resolve(secretName{Project: project, Location: location})
	if err != nil {
		return nil, err
	}
	prefix := "projects/" + sn.Project + "/secrets/"
	if location != "" {
		prefix = "projects/" + sn.Project + "/locations/" + location + "/secrets/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(sn.Project)
	if err != nil {
		return nil, err
	}
	if err := s.sweep(db); err != nil {
		return nil, err
	}
	size := r.GetPageSize()
	if size <= 0 || size > 25000 {
		size = 25000
	}
	rows, err := db.Query(`SELECT name, spec FROM sm_secrets WHERE substr(name, 1, ?) = ? ORDER BY name`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &secretmanagerpb.ListSecretsResponse{}
	var last string
	total := int32(0)
	for rows.Next() {
		var name, spec string
		if err := rows.Scan(&name, &spec); err != nil {
			return nil, err
		}
		var sec secretmanagerpb.Secret
		if err := protojson.Unmarshal([]byte(spec), &sec); err != nil {
			return nil, err
		}
		if !filter.Match(secretFields{&sec, s.outName(sec.Name)}) {
			continue
		}
		total++
		if name <= r.GetPageToken() {
			continue
		}
		if int32(len(res.Secrets)) == size {
			res.NextPageToken = last
			continue
		}
		res.Secrets = append(res.Secrets, s.outSecret(&sec))
		last = name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Like Google's, the total isn't counted when there's a filter.
	if filter == nil {
		res.TotalSize = total
	}
	return res, nil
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
	if err := s.applyTTL(next); err != nil {
		return nil, err
	}
	if err := validateSecret(next, cur.GetReplication() == nil); err != nil {
		return nil, err
	}
	if !proto.Equal(next.GetRotation(), cur.GetRotation()) {
		if t := next.GetRotation().GetNextRotationTime(); t != nil && !t.AsTime().After(s.now()) {
			return nil, status.Error(codes.InvalidArgument, "rotation.next_rotation_time must be in the future.")
		}
	}
	latest, err := latestVersion(db, next.Name)
	if err != nil {
		return nil, err
	}
	if err := validateAliases(next.VersionAliases, latest); err != nil {
		return nil, err
	}
	next.Etag = etag(next)
	expire, rotate := dueTimes(next)
	if err := saveSpec(db, `UPDATE sm_secrets SET spec = ?, expire_at = ?, rotate_at = ? WHERE name = ?`, next, expire, rotate, next.Name); err != nil {
		return nil, err
	}
	s.emit(next, "SECRET_UPDATE", nil, nil)
	return s.outSecret(next), nil
}

// deleteSecretRows removes a secret, its versions and its policy.
func deleteSecretRows(db *sql.DB, name string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM sm_secrets WHERE name = ?`,
		`DELETE FROM sm_versions WHERE secret = ?`,
		`DELETE FROM iam_policies WHERE resource = ?`,
	} {
		if _, err := tx.Exec(q, name); err != nil {
			return err
		}
	}
	return tx.Commit()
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
	if err := deleteSecretRows(db, cur.Name); err != nil {
		return nil, err
	}
	s.emit(cur, "SECRET_DELETE", nil, map[string]string{"deleteType": "REQUESTED"})
	return &emptypb.Empty{}, nil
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
	sealed := s.sealer.Seal(r.GetPayload().GetData(), v.Name)
	if err := saveSpec(db, `INSERT INTO sm_versions (spec, secret, number, payload) VALUES (?, ?, ?, ?)`, v, sec.Name, n, sealed); err != nil {
		return nil, err
	}
	s.emit(sec, "SECRET_VERSION_ADD", v, nil)
	return s.outVersion(v), nil
}

// replicationStatus mirrors the secret's replication policy, as a version's
// replication_status does. A regional secret has none.
func replicationStatus(rep *secretmanagerpb.Replication) *secretmanagerpb.ReplicationStatus {
	if rep == nil {
		return nil
	}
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
func (s *Service) loadVersion(name string) (*sql.DB, *secretmanagerpb.Secret, *secretmanagerpb.SecretVersion, []byte, error) {
	sn, ref, err := parseVersionName(name)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	db, sec, err := s.loadSecret(sn.String())
	if err != nil {
		return nil, nil, nil, nil, err
	}
	latest, err := latestVersion(db, sec.Name)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	n, err := resolveVersion(ref, latest, sec.VersionAliases)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var spec string
	var payload []byte
	err = db.QueryRow(`SELECT spec, payload FROM sm_versions WHERE secret = ? AND number = ?`, sec.Name, n).Scan(&spec, &payload)
	if err == sql.ErrNoRows {
		return nil, nil, nil, nil, versionNotFound(s.outName(versionName(sec.Name, n)))
	}
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var v secretmanagerpb.SecretVersion
	if err := protojson.Unmarshal([]byte(spec), &v); err != nil {
		return nil, nil, nil, nil, err
	}
	return db, sec, &v, payload, nil
}

func (s *Service) GetSecretVersion(_ context.Context, r *secretmanagerpb.GetSecretVersionRequest) (*secretmanagerpb.SecretVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, v, _, err := s.loadVersion(r.GetName())
	return s.outVersion(v), err
}

// versionFields lets a filter read a secret version.
type versionFields struct {
	v    *secretmanagerpb.SecretVersion
	name string
}

func (f versionFields) Field(path string) (Value, bool) {
	switch path {
	case "name":
		return Value{S: f.name}, true
	case "etag":
		return Value{S: f.v.Etag}, f.v.Etag != ""
	case "state":
		return Value{S: f.v.State.String()}, true
	case "create_time":
		return tsValue(f.v.CreateTime)
	case "destroy_time":
		return tsValue(f.v.DestroyTime)
	case "scheduled_destroy_time":
		return tsValue(f.v.ScheduledDestroyTime)
	}
	return Value{}, false
}

func (s *Service) ListSecretVersions(_ context.Context, r *secretmanagerpb.ListSecretVersionsRequest) (*secretmanagerpb.ListSecretVersionsResponse, error) {
	filter, err := ParseFilter(r.GetFilter(), VersionSchema)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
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
	rows, err := db.Query(`SELECT number, spec FROM sm_versions WHERE secret = ? ORDER BY number DESC`, sec.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &secretmanagerpb.ListSecretVersionsResponse{}
	var last int64
	total := int32(0)
	for rows.Next() {
		var n int64
		var spec string
		if err := rows.Scan(&n, &spec); err != nil {
			return nil, err
		}
		var v secretmanagerpb.SecretVersion
		if err := protojson.Unmarshal([]byte(spec), &v); err != nil {
			return nil, err
		}
		if !filter.Match(versionFields{&v, s.outName(v.Name)}) {
			continue
		}
		total++
		if n >= before {
			continue
		}
		if int32(len(res.Versions)) == size {
			res.NextPageToken = strconv.FormatInt(last, 10)
			continue
		}
		res.Versions = append(res.Versions, s.outVersion(&v))
		last = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if filter == nil {
		res.TotalSize = total
	}
	return res, nil
}

func (s *Service) AccessSecretVersion(_ context.Context, r *secretmanagerpb.AccessSecretVersionRequest) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, v, sealed, err := s.loadVersion(r.GetName())
	if err != nil {
		return nil, err
	}
	if v.State != secretmanagerpb.SecretVersion_ENABLED {
		return nil, status.Errorf(codes.FailedPrecondition, "Secret version [%s] is %s, so it can't be accessed.", s.outName(v.Name), v.State)
	}
	data, err := s.sealer.Open(sealed, v.Name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	crc := crc32c(data)
	return &secretmanagerpb.AccessSecretVersionResponse{
		Name:    s.outName(v.Name),
		Payload: &secretmanagerpb.SecretPayload{Data: data, DataCrc32C: &crc},
	}, nil
}

// saveVersion writes a version's new state. Callers hold s.mu.
func saveVersion(db *sql.DB, v *secretmanagerpb.SecretVersion, payload []byte) error {
	var destroyAt any
	if v.State == secretmanagerpb.SecretVersion_DISABLED && v.ScheduledDestroyTime != nil {
		destroyAt = v.ScheduledDestroyTime.AsTime().Unix()
	}
	n, _ := strconv.ParseInt(v.Name[strings.LastIndex(v.Name, "/")+1:], 10, 64)
	secret := v.Name[:strings.LastIndex(v.Name, "/versions/")]
	return saveSpec(db, `UPDATE sm_versions SET spec = ?, payload = ?, destroy_at = ? WHERE secret = ? AND number = ?`, v, payload, destroyAt, secret, n)
}

// setState moves a version to another state. Destroying wipes the value, or,
// when the secret has a version_destroy_ttl, disables the version and
// schedules the wipe: enabling it before then cancels it.
func (s *Service) setState(name, wantEtag string, to secretmanagerpb.SecretVersion_State) (*secretmanagerpb.SecretVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, sec, v, payload, err := s.loadVersion(name)
	if err != nil {
		return nil, err
	}
	if wantEtag != "" && wantEtag != v.Etag {
		return nil, status.Error(codes.Aborted, "The secret version changed since it was read (etag mismatch). Read it again and retry.")
	}
	if v.State == secretmanagerpb.SecretVersion_DESTROYED {
		return nil, status.Errorf(codes.FailedPrecondition, "Secret version [%s] is destroyed, so its state can't change.", s.outName(v.Name))
	}
	event := "SECRET_VERSION_ENABLE"
	switch to {
	case secretmanagerpb.SecretVersion_ENABLED:
		v.State, v.ScheduledDestroyTime = to, nil
	case secretmanagerpb.SecretVersion_DISABLED:
		v.State = to
		event = "SECRET_VERSION_DISABLE"
	case secretmanagerpb.SecretVersion_DESTROYED:
		if ttl := sec.GetVersionDestroyTtl(); ttl != nil && ttl.AsDuration() > 0 {
			if v.ScheduledDestroyTime != nil {
				return s.outVersion(v), nil // already scheduled: the date stands
			}
			v.State = secretmanagerpb.SecretVersion_DISABLED
			v.ScheduledDestroyTime = timestamppb.New(s.now().Add(ttl.AsDuration()))
			event = "SECRET_VERSION_DESTROY_SCHEDULED"
		} else {
			v.State, v.ScheduledDestroyTime, v.DestroyTime = to, nil, timestamppb.New(s.now())
			payload = nil
			event = "SECRET_VERSION_DESTROY"
		}
	}
	v.Etag = etag(v)
	if err := saveVersion(db, v, payload); err != nil {
		return nil, err
	}
	s.emit(sec, event, v, nil)
	return s.outVersion(v), nil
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

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, name, r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, _, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

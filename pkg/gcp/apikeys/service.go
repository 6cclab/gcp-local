// Package apikeys serves the API Keys API (apikeys.googleapis.com v2): keys,
// their key strings, and soft delete with undelete. Keys aren't checked on
// requests to other gcp-local services.
package apikeys

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/apikeys/apiv2/apikeyspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "apikeys"

var migrations = []string{`
CREATE TABLE apikeys_keys (
	id TEXT PRIMARY KEY,
	spec BLOB NOT NULL
);
` + lro.Schema("apikeys_operations")}

var keyID = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// opPrefix starts every operation name. The project follows it, then a dot:
// operations/akmf.PROJECT.ID. Google's names carry the project number the
// same way (operations/akmf.p7-NUMBER-…).
const opPrefix = "operations/akmf."

type Service struct {
	pb.UnimplementedApiKeysServer
	ops      *lro.Store
	stateDir string
	now      func() time.Time
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// Open opens API Keys. A nil clock uses time.Now.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.ops = &lro.Store{Table: "apikeys_operations", Lock: &s.mu, DB: s.db}
	return s
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	clear(s.dbs)
	return errors.Join(errs...)
}

func (s *Service) Handler() (http.Handler, error) {
	h := &rest.Handler{}
	if err := h.Register(pb.File_google_api_apikeys_v2_apikeys_proto.Services().ByName("ApiKeys"), s); err != nil {
		return nil, err
	}
	get := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods().ByName("GetOperation")
	if err := h.AddRule(get, &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=operations/*}"}}, s); err != nil {
		return nil, err
	}
	return h, nil
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db := s.dbs[project]; db != nil {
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
	s.dbs[project] = db
	return db, nil
}

// parent resolves projects/PROJECT/locations/global, by project ID or number.
func (s *Service) parent(raw string) (string, error) {
	p := strings.Split(raw, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" {
		return "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT/locations/global.", raw)
	}
	if p[3] != "global" {
		return "", status.Errorf(codes.InvalidArgument, "API keys are global: use projects/%s/locations/global.", p[1])
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, p[1])
	if !ok {
		return "", status.Errorf(codes.PermissionDenied, "Project %s not found or permission denied.", p[1])
	}
	return project, nil
}

// key resolves a key name to its project and ID. Names carry the project
// number, as Google's do; the project ID works too.
func (s *Service) key(raw string) (project, id string, err error) {
	parent, id, ok := strings.Cut(raw, "/keys/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid key name %q.", raw)
	}
	project, err = s.parent(parent)
	return project, id, err
}

func keyName(project, id string) string {
	return "projects/" + gcplocal.ProjectNumber(project) + "/locations/global/keys/" + id
}

type reader interface {
	QueryRow(string, ...any) *sql.Row
}

// readKey returns a key, deleted ones too.
func readKey(db reader, project, id string) (*pb.Key, error) {
	var spec []byte
	err := db.QueryRow(`SELECT spec FROM apikeys_keys WHERE id = ?`, id).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Key %s was not found.", keyName(project, id))
	}
	if err != nil {
		return nil, err
	}
	k := &pb.Key{}
	return k, proto.Unmarshal(spec, k)
}

func (s *Service) live(project, id string) (*pb.Key, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	k, err := readKey(db, project, id)
	if err == nil && k.DeleteTime != nil {
		return nil, status.Errorf(codes.NotFound, "Key %s was not found.", k.Name)
	}
	return k, err
}

func (s *Service) GetKey(_ context.Context, r *pb.GetKeyRequest) (*pb.Key, error) {
	project, id, err := s.key(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := s.live(project, id)
	if err != nil {
		return nil, err
	}
	k.KeyString = "" // only GetKeyString returns it
	return k, nil
}

func (s *Service) GetKeyString(_ context.Context, r *pb.GetKeyStringRequest) (*pb.GetKeyStringResponse, error) {
	name, ok := strings.CutSuffix(r.GetName(), "/keyString")
	if !ok {
		name = r.GetName()
	}
	project, id, err := s.key(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := s.live(project, id)
	if err != nil {
		return nil, err
	}
	return &pb.GetKeyStringResponse{KeyString: k.KeyString}, nil
}

// ListKeys lists in key ID order; deleted keys only with show_deleted.
func (s *Service) ListKeys(_ context.Context, r *pb.ListKeysRequest) (*pb.ListKeysResponse, error) {
	project, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	size := r.GetPageSize()
	if size < 0 {
		return nil, status.Error(codes.InvalidArgument, "Specify a nonnegative page size.")
	}
	if size == 0 || size > 300 {
		size = 300
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM apikeys_keys WHERE id > ? ORDER BY id`, r.GetPageToken())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListKeysResponse{}
	for rows.Next() {
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		k := &pb.Key{}
		if err := proto.Unmarshal(spec, k); err != nil {
			return nil, err
		}
		if k.DeleteTime != nil && !r.GetShowDeleted() {
			continue
		}
		if len(out.Keys) == int(size) {
			last := out.Keys[len(out.Keys)-1].Name
			out.NextPageToken = last[strings.LastIndex(last, "/")+1:]
			break
		}
		k.KeyString = ""
		out.Keys = append(out.Keys, k)
	}
	return out, rows.Err()
}

func (s *Service) CreateKey(_ context.Context, r *pb.CreateKeyRequest) (*longrunningpb.Operation, error) {
	project, err := s.parent(r.GetParent())
	if err != nil {
		return nil, err
	}
	id := r.GetKeyId()
	if id == "" {
		id = uuid()
	} else if !keyID.MatchString(id) {
		return nil, status.Error(codes.InvalidArgument, "The key ID must match [a-z]([a-z0-9-]{0,61}[a-z0-9])?.")
	}
	k := proto.CloneOf(r.GetKey())
	if k == nil {
		k = &pb.Key{}
	}
	return s.mutate(project, func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		if _, err := readKey(tx, project, id); err == nil {
			return nil, status.Errorf(codes.AlreadyExists, "Key %s already exists.", keyName(project, id))
		} else if status.Code(err) != codes.NotFound {
			return nil, err
		}
		k.Name, k.Uid, k.KeyString = keyName(project, id), uuid(), keyString()
		k.CreateTime, k.UpdateTime, k.DeleteTime = now, now, nil
		k.Etag = etag()
		return k, s.write(tx, id, k, true)
	})
}

func (s *Service) UpdateKey(_ context.Context, r *pb.UpdateKeyRequest) (*longrunningpb.Operation, error) {
	in := r.GetKey()
	project, id, err := s.key(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"display_name", "restrictions", "annotations"}
	}
	for _, path := range paths {
		top, _, _ := strings.Cut(path, ".")
		if top != "display_name" && top != "restrictions" && top != "annotations" {
			return nil, status.Errorf(codes.InvalidArgument, "Field %s can't be updated.", path)
		}
	}
	return s.mutate(project, func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		k, err := readKey(tx, project, id)
		if err != nil {
			return nil, err
		}
		if k.DeleteTime != nil {
			return nil, status.Errorf(codes.NotFound, "Key %s was not found.", k.Name)
		}
		if in.GetEtag() != "" && in.GetEtag() != k.Etag {
			return nil, status.Error(codes.Aborted, "The etag doesn't match. Fetch the key and try again.")
		}
		if err := rest.ApplyMask(k, proto.Clone(in), paths); err != nil {
			return nil, err
		}
		k.UpdateTime, k.Etag = now, etag()
		return withoutString(k), s.write(tx, id, k, false)
	})
}

func (s *Service) DeleteKey(_ context.Context, r *pb.DeleteKeyRequest) (*longrunningpb.Operation, error) {
	project, id, err := s.key(r.GetName())
	if err != nil {
		return nil, err
	}
	return s.mutate(project, func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		k, err := readKey(tx, project, id)
		if err != nil {
			return nil, err
		}
		if k.DeleteTime != nil {
			return nil, status.Errorf(codes.NotFound, "Key %s was not found.", k.Name)
		}
		if r.GetEtag() != "" && r.GetEtag() != k.Etag {
			return nil, status.Error(codes.Aborted, "The etag doesn't match. Fetch the key and try again.")
		}
		k.DeleteTime, k.UpdateTime, k.Etag = now, now, etag()
		return withoutString(k), s.write(tx, id, k, false)
	})
}

func (s *Service) UndeleteKey(_ context.Context, r *pb.UndeleteKeyRequest) (*longrunningpb.Operation, error) {
	project, id, err := s.key(r.GetName())
	if err != nil {
		return nil, err
	}
	return s.mutate(project, func(tx *sql.Tx, now *timestamppb.Timestamp) (proto.Message, error) {
		k, err := readKey(tx, project, id)
		if err != nil {
			return nil, err
		}
		if k.DeleteTime == nil {
			return nil, status.Errorf(codes.FailedPrecondition, "Key %s isn't deleted.", k.Name)
		}
		k.DeleteTime, k.UpdateTime, k.Etag = nil, now, etag()
		return withoutString(k), s.write(tx, id, k, false)
	})
}

// GetOperation returns an operation by its name, operations/akmf.PROJECT.ID.
func (s *Service) GetOperation(_ context.Context, r *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	rest, ok := strings.CutPrefix(r.GetName(), opPrefix)
	project, _, found := strings.Cut(rest, ".")
	if !ok || !found || gcplocal.ValidateProjectID(project) != nil {
		return nil, status.Errorf(codes.NotFound, "Operation %s doesn't exist.", r.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return s.ops.ReadLocked(db, r.GetName())
}

func (s *Service) write(tx *sql.Tx, id string, k *pb.Key, insert bool) error {
	spec, err := proto.Marshal(k)
	if err != nil {
		return err
	}
	if insert {
		_, err = tx.Exec(`INSERT INTO apikeys_keys (id, spec) VALUES (?, ?)`, id, spec)
	} else {
		_, err = tx.Exec(`UPDATE apikeys_keys SET spec = ? WHERE id = ?`, spec, id)
	}
	return err
}

func (s *Service) mutate(project string, apply func(*sql.Tx, *timestamppb.Timestamp) (proto.Message, error)) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	response, err := apply(tx, timestamppb.New(s.now()))
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: opPrefix + project + "." + uuid()}
	if err := s.ops.FinishLocked(tx, op, response, nil); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

func withoutString(k *pb.Key) *pb.Key {
	out := proto.CloneOf(k)
	out.KeyString = ""
	return out
}

func uuid() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func etag() string {
	b := make([]byte, 12)
	rand.Read(b)
	return `W/"` + hex.EncodeToString(b) + `"`
}

// keyString is shaped like Google's: AIza and 35 URL-safe characters.
func keyString() string {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	b := make([]byte, 35)
	rand.Read(b)
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return "AIza" + string(b)
}

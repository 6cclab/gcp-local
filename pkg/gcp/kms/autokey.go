package kms

// Cloud KMS Autokey: AutokeyConfig names the project where keys are made
// (for a folder, or for one project), and a KeyHandle asks for a key for one
// resource type, which Autokey creates in the key project: a key ring named
// autokey in the handle's location, and in it an HSM key with a symmetric
// algorithm and a yearly rotation, named after the handle. Creating a handle
// is a long-running operation, finished when the request returns. gcp-local
// doesn't grant the resource's service agent access to the key, as Autokey
// does: IAM policies on the key stay as you set them.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

const (
	autokeyRing     = "autokey"
	autokeyRotation = 365 * 24 * time.Hour
)

var (
	resourceTypePattern = regexp.MustCompile(`^[a-z][a-z0-9]*\.googleapis\.com/[A-Za-z]+$`)
	typeFilter          = regexp.MustCompile(`^\s*resource_type_selector\s*[:=]\s*"?([^"\s]+)"?\s*$`)
	folderConfigPattern = regexp.MustCompile(`^folders/[0-9]+/autokeyConfig$`)
	projectConfigRe     = regexp.MustCompile(`^projects/([^/]+)/autokeyConfig$`)
	keyProjectPattern   = regexp.MustCompile(`^projects/([a-z][a-z0-9-]{4,28}[a-z0-9]|[0-9]+)$`)
)

type autokeyServer struct {
	kmspb.UnimplementedAutokeyServer
	s *Service
}

type autokeyAdminServer struct {
	kmspb.UnimplementedAutokeyAdminServer
	s *Service
}

// ---- AutokeyConfig ----

// configDB is the database holding a config: the project's, or for a folder
// a database of its own in the state directory. Callers hold s.mu.
func (s *Service) configDB(name string) (*sql.DB, error) {
	if m := projectConfigRe.FindStringSubmatch(name); m != nil {
		project := m[1]
		if resolved, ok := gcplocal.ResolveProject(s.stateDir, project); ok {
			project = resolved
		}
		if err := gcplocal.ValidateProjectID(project); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid project in %q.", name)
		}
		return s.db(project)
	}
	if !folderConfigPattern.MatchString(name) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid name %q: use folders/FOLDER_ID/autokeyConfig or projects/PROJECT_ID/autokeyConfig.", name)
	}
	if s.folders == nil {
		db, err := local.OpenDB(filepath.Join(s.stateDir, "kms-folders"))
		if err != nil {
			return nil, err
		}
		if err := local.Migrate(db, "kms-folders", []string{`CREATE TABLE kms_autokey_configs (name TEXT PRIMARY KEY, spec TEXT NOT NULL);`}); err != nil {
			db.Close()
			return nil, err
		}
		s.folders = db
	}
	return s.folders, nil
}

func (s *Service) loadConfigLocked(name string) (*kmspb.AutokeyConfig, error) {
	db, err := s.configDB(name)
	if err != nil {
		return nil, err
	}
	cfg := &kmspb.AutokeyConfig{}
	found, err := load(db, "kms_autokey_configs", name, cfg)
	if err != nil {
		return nil, err
	}
	if !found {
		return &kmspb.AutokeyConfig{Name: name, State: kmspb.AutokeyConfig_UNINITIALIZED}, nil
	}
	return cfg, nil
}

func etagOf(c *kmspb.AutokeyConfig) string {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(&kmspb.AutokeyConfig{Name: c.Name, KeyProject: c.KeyProject, KeyProjectResolutionMode: c.KeyProjectResolutionMode})
	return fmt.Sprintf("%x", sha256.Sum256(b))[:16]
}

func (a autokeyAdminServer) UpdateAutokeyConfig(_ context.Context, r *kmspb.UpdateAutokeyConfigRequest) (*kmspb.AutokeyConfig, error) {
	in := r.GetAutokeyConfig()
	s := a.s
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.loadConfigLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(cur).(*kmspb.AutokeyConfig)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"key_project", "key_project_resolution_mode"}
	}
	for _, p := range paths {
		switch p {
		case "key_project":
			upd.KeyProject = in.GetKeyProject()
		case "key_project_resolution_mode":
			upd.KeyProjectResolutionMode = in.GetKeyProjectResolutionMode()
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Can't update %q: use key_project or key_project_resolution_mode.", p)
		}
	}
	if in.GetEtag() != "" && cur.Etag != "" && in.GetEtag() != cur.Etag {
		return nil, status.Error(codes.Aborted, "The AutokeyConfig changed since you read it: read it again and retry with the new etag.")
	}
	// A key project with no mode means a dedicated key project; the mode is
	// stored as sent, so Terraform sees no change.
	mode := upd.KeyProjectResolutionMode
	if mode == kmspb.AutokeyConfig_KEY_PROJECT_RESOLUTION_MODE_UNSPECIFIED && upd.KeyProject != "" {
		mode = kmspb.AutokeyConfig_DEDICATED_KEY_PROJECT
	}
	switch mode {
	case kmspb.AutokeyConfig_DEDICATED_KEY_PROJECT:
		if !keyProjectPattern.MatchString(upd.KeyProject) {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid key_project %q: use projects/PROJECT_ID or projects/PROJECT_NUMBER.", upd.KeyProject)
		}
		upd.State = kmspb.AutokeyConfig_ACTIVE
	case kmspb.AutokeyConfig_RESOURCE_PROJECT, kmspb.AutokeyConfig_DISABLED:
		if upd.KeyProject != "" {
			return nil, status.Errorf(codes.InvalidArgument, "key_project is %q: leave it empty with the %s resolution mode.", upd.KeyProject, upd.KeyProjectResolutionMode)
		}
		upd.State = kmspb.AutokeyConfig_ACTIVE
		if upd.KeyProjectResolutionMode == kmspb.AutokeyConfig_DISABLED {
			upd.State = kmspb.AutokeyConfig_UNINITIALIZED
		}
	default:
		upd.State = kmspb.AutokeyConfig_UNINITIALIZED
	}
	upd.Etag = etagOf(upd)
	db, err := s.configDB(upd.Name)
	if err != nil {
		return nil, err
	}
	return upd, save(db, "kms_autokey_configs", upd.Name, upd)
}

func (a autokeyAdminServer) GetAutokeyConfig(_ context.Context, r *kmspb.GetAutokeyConfigRequest) (*kmspb.AutokeyConfig, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	return a.s.loadConfigLocked(r.GetName())
}

// projectFolder is the folder a project is in, from the project's metadata
// (Resource Manager v1 gives {"type": "folder", "id": "123"}, v3 "folders/123").
func projectFolder(db *sql.DB) string {
	var spec string
	if db.QueryRow(`SELECT spec FROM project_metadata WHERE id = 1`).Scan(&spec) != nil {
		return ""
	}
	var m struct {
		Parent json.RawMessage `json:"parent"`
	}
	if json.Unmarshal([]byte(spec), &m) != nil || len(m.Parent) == 0 {
		return ""
	}
	var v3 string
	if json.Unmarshal(m.Parent, &v3) == nil && strings.HasPrefix(v3, "folders/") {
		return v3
	}
	var v1 struct{ Type, ID string }
	if json.Unmarshal(m.Parent, &v1) == nil && v1.Type == "folder" && v1.ID != "" {
		return "folders/" + v1.ID
	}
	return ""
}

// effectiveKeyProjectLocked is where Autokey makes keys for a project's
// resources: the project's own config wins, then its folder's.
func (s *Service) effectiveKeyProjectLocked(project string) (string, error) {
	cfg, err := s.loadConfigLocked("projects/" + project + "/autokeyConfig")
	if err != nil {
		return "", err
	}
	if cfg.KeyProjectResolutionMode == kmspb.AutokeyConfig_KEY_PROJECT_RESOLUTION_MODE_UNSPECIFIED && cfg.KeyProject == "" {
		db, err := s.db(project)
		if err != nil {
			return "", err
		}
		folder := projectFolder(db)
		if folder == "" {
			return "", nil
		}
		if cfg, err = s.loadConfigLocked(folder + "/autokeyConfig"); err != nil {
			return "", err
		}
	}
	switch cfg.KeyProjectResolutionMode {
	case kmspb.AutokeyConfig_DEDICATED_KEY_PROJECT, kmspb.AutokeyConfig_KEY_PROJECT_RESOLUTION_MODE_UNSPECIFIED:
		return cfg.KeyProject, nil
	case kmspb.AutokeyConfig_RESOURCE_PROJECT:
		return "projects/" + project, nil
	}
	return "", nil
}

func (a autokeyAdminServer) ShowEffectiveAutokeyConfig(_ context.Context, r *kmspb.ShowEffectiveAutokeyConfigRequest) (*kmspb.ShowEffectiveAutokeyConfigResponse, error) {
	project, ok := strings.CutPrefix(r.GetParent(), "projects/")
	if !ok || strings.Contains(project, "/") || project == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID.", r.GetParent())
	}
	if resolved, ok := gcplocal.ResolveProject(a.s.stateDir, project); ok {
		project = resolved
	}
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parent %q.", r.GetParent())
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	kp, err := a.s.effectiveKeyProjectLocked(project)
	if err != nil {
		return nil, err
	}
	return &kmspb.ShowEffectiveAutokeyConfigResponse{KeyProject: kp}, nil
}

// ---- Key handles ----

func parseHandleParent(parent string) (project, location string, err error) {
	return parseLocation(parent)
}

func newHandleID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (a autokeyServer) CreateKeyHandle(ctx context.Context, r *kmspb.CreateKeyHandleRequest) (*longrunningpb.Operation, error) {
	s := a.s
	project, location, err := parseHandleParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	id := r.GetKeyHandleId()
	if id == "" {
		id = newHandleID()
	}
	name := r.GetParent() + "/keyHandles/" + id
	if !idPattern.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid key_handle_id %q: use 1 to 63 letters, digits, hyphens and underscores.", id)
	}
	selector := r.GetKeyHandle().GetResourceTypeSelector()
	if !resourceTypePattern.MatchString(selector) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid resource_type_selector %q: use a resource type like storage.googleapis.com/Bucket.", selector)
	}

	s.mu.Lock()
	db, err := s.db(project)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if found, err := load(db, "kms_key_handles", name, &kmspb.KeyHandle{}); err != nil || found {
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "KeyHandle %s already exists.", name)
	}
	keyProject, err := s.effectiveKeyProjectLocked(project)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if keyProject == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "Autokey isn't set up for project %s: update its AutokeyConfig (or its folder's) with a key project first.", project)
	}
	if resolved, ok := gcplocal.ResolveProject(s.stateDir, strings.TrimPrefix(keyProject, "projects/")); ok {
		keyProject = "projects/" + resolved
	}

	ring := keyProject + "/locations/" + location + "/keyRings/" + autokeyRing
	if _, err := s.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: keyProject + "/locations/" + location, KeyRingId: autokeyRing}); err != nil && status.Code(err) != codes.AlreadyExists {
		return nil, err
	}
	key, err := s.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: id, CryptoKey: &kmspb.CryptoKey{
		Purpose:          kmspb.CryptoKey_ENCRYPT_DECRYPT,
		VersionTemplate:  &kmspb.CryptoKeyVersionTemplate{ProtectionLevel: kmspb.ProtectionLevel_HSM, Algorithm: kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION},
		RotationSchedule: &kmspb.CryptoKey_RotationPeriod{RotationPeriod: durationpb.New(autokeyRotation)},
	}})
	if err != nil {
		return nil, err
	}

	handle := &kmspb.KeyHandle{Name: name, KmsKey: key.Name, ResourceTypeSelector: selector}
	meta, err := anypb.New(&kmspb.CreateKeyHandleMetadata{})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/" + rand.Text(), Metadata: meta}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := save(db, "kms_key_handles", name, handle); err != nil {
		return nil, err
	}
	if err := s.Store.FinishLocked(db, op, handle, nil); err != nil {
		return nil, err
	}
	return op, nil
}

func (a autokeyServer) GetKeyHandle(_ context.Context, r *kmspb.GetKeyHandleRequest) (*kmspb.KeyHandle, error) {
	project, _, err := parseHandleName(r.GetName())
	if err != nil {
		return nil, err
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(project)
	if err != nil {
		return nil, err
	}
	h := &kmspb.KeyHandle{}
	if found, err := load(db, "kms_key_handles", r.GetName(), h); err != nil {
		return nil, err
	} else if !found {
		return nil, status.Errorf(codes.NotFound, "KeyHandle %s not found.", r.GetName())
	}
	return h, nil
}

func parseHandleName(name string) (project, location string, err error) {
	i := strings.LastIndex(name, "/keyHandles/")
	if i < 0 || !idPattern.MatchString(name[i+len("/keyHandles/"):]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid key handle name %q: use projects/PROJECT_ID/locations/LOCATION/keyHandles/KEY_HANDLE_ID.", name)
	}
	return parseHandleParent(name[:i])
}

func (a autokeyServer) ListKeyHandles(_ context.Context, r *kmspb.ListKeyHandlesRequest) (*kmspb.ListKeyHandlesResponse, error) {
	project, _, err := parseHandleParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	selector := ""
	if f := r.GetFilter(); f != "" {
		m := typeFilter.FindStringSubmatch(f)
		if m == nil {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid filter %q: gcp-local filters key handles by resource_type_selector, like resource_type_selector=\"storage.googleapis.com/Bucket\".", f)
		}
		selector = m[1]
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(project)
	if err != nil {
		return nil, err
	}
	names, err := namesUnder(db, "kms_key_handles", r.GetParent()+"/keyHandles/")
	if err != nil {
		return nil, err
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &kmspb.ListKeyHandlesResponse{NextPageToken: next}
	for _, n := range pg {
		h := &kmspb.KeyHandle{}
		if _, err := load(db, "kms_key_handles", n, h); err != nil {
			return nil, err
		}
		if selector == "" || h.ResourceTypeSelector == selector {
			out.KeyHandles = append(out.KeyHandles, h)
		}
	}
	return out, nil
}

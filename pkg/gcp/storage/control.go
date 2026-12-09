package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/storage/control/apiv2/controlpb"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type control struct {
	pb.UnimplementedStorageControlServer
	store *Service
}

func (s *Service) controlHandler() http.Handler {
	c := &control{store: s}
	h := &rest.Handler{}
	if err := h.Register(pb.File_google_storage_control_v2_storage_control_proto.Services().ByName("StorageControl"), c); err != nil {
		panic(err)
	}
	g := grpc.NewServer()
	pb.RegisterStorageControlServer(g, c)
	return rest.Mux(g, h)
}

func bucketFeatureEnabled(raw json.RawMessage) bool {
	var cfg struct{ Enabled bool }
	json.Unmarshal(raw, &cfg)
	return cfg.Enabled
}

func uniformAccess(raw json.RawMessage) bool {
	var cfg struct{ UniformBucketLevelAccess, BucketPolicyOnly json.RawMessage }
	json.Unmarshal(raw, &cfg)
	return bucketFeatureEnabled(cfg.UniformBucketLevelAccess) || bucketFeatureEnabled(cfg.BucketPolicyOnly)
}

func validateHNS(old, fields map[string]json.RawMessage, iam json.RawMessage) error {
	enabled := bucketFeatureEnabled(fields["hierarchicalNamespace"])
	if old != nil && enabled != bucketFeatureEnabled(old["hierarchicalNamespace"]) {
		return badRequest("invalid", "Hierarchical namespace can only be set when creating a bucket.")
	}
	if enabled && !uniformAccess(iam) {
		return badRequest("invalid", "Hierarchical namespace requires uniform bucket-level access.")
	}
	return nil
}

func parseControlName(name, collection string) (string, string, error) {
	p := strings.SplitN(name, "/", 6)
	if len(p) < 4 || p[0] != "projects" || p[1] == "" || p[2] != "buckets" || p[3] == "" {
		return "", "", status.Error(codes.InvalidArgument, "Invalid bucket resource name.")
	}
	if collection == "" && len(p) == 4 {
		return p[3], "", nil
	}
	if len(p) == 6 && p[4] == collection && p[5] != "" {
		return p[3], p[5], nil
	}
	return "", "", status.Error(codes.InvalidArgument, "Invalid resource name.")
}

func controlError(err error) error {
	if err == nil {
		return nil
	}
	ae := asAPIError(err)
	code := codes.Internal
	switch ae.Code {
	case 404:
		code = codes.NotFound
	case 409:
		code = codes.AlreadyExists
	case 400:
		code = codes.InvalidArgument
	case 403:
		code = codes.PermissionDenied
	case 412:
		code = codes.FailedPrecondition
	}
	return status.Error(code, ae.Message)
}

func folderBucket(s *Service, bucket string) (*sql.DB, error) {
	b, err := s.getBucketLocked(bucket)
	if err != nil {
		return nil, controlError(err)
	}
	if !bucketFeatureEnabled(b.Extra["hierarchicalNamespace"]) {
		return nil, status.Error(codes.FailedPrecondition, "The bucket does not have hierarchical namespace enabled.")
	}
	return s.dbs[b.Project], nil
}

func folderParent(name string) string {
	index := strings.LastIndex(strings.TrimSuffix(name, "/"), "/")
	return name[:index+1]
}

func validateFolder(name string) error {
	if name == "" || !strings.HasSuffix(name, "/") || strings.HasPrefix(name, "/") || strings.Contains(name, "//") {
		return status.Error(codes.InvalidArgument, "Folder ID must end in a slash and contain non-empty path segments.")
	}
	return controlError(validateObjectName(name))
}

func createParents(tx *sql.Tx, bucket, name string, now int64) error {
	for i, c := range name {
		if c == '/' {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO folders(bucket,name,created_at,updated_at) VALUES(?,?,?,?)`, bucket, name[:i+1], now, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func controlBucketName(bucket string) string { return "projects/_/buckets/" + bucket }

func readFolder(db queryer, bucket, id string) (*pb.Folder, error) {
	var created, updated, meta int64
	err := db.QueryRow(`SELECT created_at,updated_at,metageneration FROM folders WHERE bucket=? AND name=?`, bucket, id).Scan(&created, &updated, &meta)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "Folder not found.")
	}
	if err != nil {
		return nil, err
	}
	return &pb.Folder{Name: controlBucketName(bucket) + "/folders/" + id, Metageneration: meta,
		CreateTime: timestamppb.New(fromMicros(created)), UpdateTime: timestamppb.New(fromMicros(updated))}, nil
}

func (c *control) CreateFolder(_ context.Context, r *pb.CreateFolderRequest) (*pb.Folder, error) {
	bucket, _, err := parseControlName(r.GetParent(), "")
	if err != nil {
		return nil, err
	}
	id := r.GetFolderId()
	if err := validateFolder(id); err != nil {
		return nil, err
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := folderBucket(s, bucket)
	if err != nil {
		return nil, err
	}
	if _, err := readFolder(db, bucket, id); err == nil {
		return nil, status.Error(codes.AlreadyExists, "Folder already exists.")
	} else if status.Code(err) != codes.NotFound {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := micros(s.now())
	if r.GetRecursive() {
		err = createParents(tx, bucket, id, now)
	} else {
		if parent := folderParent(id); parent != "" {
			if _, err := readFolder(tx, bucket, parent); err != nil {
				return nil, err
			}
		}
		_, err = tx.Exec(`INSERT INTO folders(bucket,name,created_at,updated_at) VALUES(?,?,?,?)`, bucket, id, now, now)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return readFolder(db, bucket, id)
}

func (c *control) GetFolder(_ context.Context, r *pb.GetFolderRequest) (*pb.Folder, error) {
	bucket, id, err := parseControlName(r.GetName(), "folders")
	if err != nil {
		return nil, err
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := folderBucket(s, bucket)
	if err != nil {
		return nil, err
	}
	f, err := readFolder(db, bucket, id)
	if err != nil {
		return nil, err
	}
	if err := checkFolderMeta(f, r.IfMetagenerationMatch, r.IfMetagenerationNotMatch); err != nil {
		return nil, err
	}
	return f, nil
}

func (c *control) ListFolders(_ context.Context, r *pb.ListFoldersRequest) (*pb.ListFoldersResponse, error) {
	bucket, _, err := parseControlName(r.GetParent(), "")
	if err != nil {
		return nil, err
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := folderBucket(s, bucket)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name,created_at,updated_at,metageneration FROM folders WHERE bucket=? AND name>? ORDER BY name`, bucket, r.GetPageToken())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListFoldersResponse{}
	prefix := r.GetPrefix()
	max := int(r.GetPageSize())
	if max <= 0 || max > 1000 {
		max = 1000
	}
	var last string
	for rows.Next() {
		var id string
		var created, updated, meta int64
		if err := rows.Scan(&id, &created, &updated, &meta); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(id, prefix) || id < r.GetLexicographicStart() || (r.GetLexicographicEnd() != "" && id >= r.GetLexicographicEnd()) {
			continue
		}
		if r.GetDelimiter() == "/" && strings.Contains(strings.TrimSuffix(strings.TrimPrefix(id, prefix), "/"), "/") {
			continue
		}
		if len(out.Folders) == max {
			out.NextPageToken = last
			break
		}
		last = id
		out.Folders = append(out.Folders, &pb.Folder{Name: controlBucketName(bucket) + "/folders/" + id, Metageneration: meta,
			CreateTime: timestamppb.New(fromMicros(created)), UpdateTime: timestamppb.New(fromMicros(updated))})
	}
	return out, rows.Err()
}

func checkFolderMeta(f *pb.Folder, match, notMatch *int64) error {
	if match != nil && *match != f.Metageneration || notMatch != nil && *notMatch == f.Metageneration {
		return status.Error(codes.FailedPrecondition, "The folder metageneration precondition failed.")
	}
	return nil
}

func (c *control) DeleteFolder(_ context.Context, r *pb.DeleteFolderRequest) (*emptypb.Empty, error) {
	bucket, id, err := parseControlName(r.GetName(), "folders")
	if err != nil {
		return nil, err
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := folderBucket(s, bucket)
	if err != nil {
		return nil, err
	}
	f, err := readFolder(db, bucket, id)
	if err != nil {
		return nil, err
	}
	if err := checkFolderMeta(f, r.IfMetagenerationMatch, r.IfMetagenerationNotMatch); err != nil {
		return nil, err
	}
	var occupied bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM folders WHERE bucket=? AND name<>? AND substr(name,1,length(?))=?
		UNION ALL SELECT 1 FROM objects WHERE bucket=? AND soft_deleted_at IS NULL AND substr(name,1,length(?))=?)`,
		bucket, id, id, id, bucket, id, id).Scan(&occupied)
	if err != nil {
		return nil, err
	}
	if occupied {
		return nil, status.Error(codes.FailedPrecondition, "The folder is not empty.")
	}
	_, err = db.Exec(`DELETE FROM folders WHERE bucket=? AND name=?`, bucket, id)
	return &emptypb.Empty{}, err
}

func completeControlOperation(parent string, message proto.Message) (*longrunningpb.Operation, error) {
	response, err := anypb.New(message)
	if err != nil {
		return nil, err
	}
	return &longrunningpb.Operation{Name: parent + "/operations/" + randomID(), Done: true,
		Result: &longrunningpb.Operation_Response{Response: response}}, nil
}

func (c *control) RenameFolder(_ context.Context, r *pb.RenameFolderRequest) (*longrunningpb.Operation, error) {
	bucket, src, err := parseControlName(r.GetName(), "folders")
	if err != nil {
		return nil, err
	}
	dst := r.GetDestinationFolderId()
	if err := validateFolder(dst); err != nil {
		return nil, err
	}
	if strings.HasPrefix(dst, src) {
		return nil, status.Error(codes.InvalidArgument, "Cannot rename a folder into itself.")
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := folderBucket(s, bucket)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	f, err := readFolder(tx, bucket, src)
	if err != nil {
		return nil, err
	}
	if err := checkFolderMeta(f, r.IfMetagenerationMatch, r.IfMetagenerationNotMatch); err != nil {
		return nil, err
	}
	if _, err := readFolder(tx, bucket, dst); err == nil {
		return nil, status.Error(codes.AlreadyExists, "The destination folder already exists.")
	} else if status.Code(err) != codes.NotFound {
		return nil, err
	}
	now := micros(s.now())
	if err := createParents(tx, bucket, folderParent(dst), now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE folders SET name=?||substr(name,length(?)+1),updated_at=?,metageneration=metageneration+1 WHERE bucket=? AND substr(name,1,length(?))=?`, dst, src, now, bucket, src, src); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE objects SET name=?||substr(name,length(?)+1) WHERE bucket=? AND substr(name,1,length(?))=?`, dst, src, bucket, src, src); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE acl SET object=?||substr(object,length(?)+1) WHERE scope='object' AND bucket=? AND substr(object,1,length(?))=?`, dst, src, bucket, src, src); err != nil {
		return nil, err
	}
	f, err = readFolder(tx, bucket, dst)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return completeControlOperation(controlBucketName(bucket), f)
}

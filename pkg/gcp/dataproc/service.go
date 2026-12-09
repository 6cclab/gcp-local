// Package dataproc serves the Dataproc API backed by local Spark containers.
package dataproc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

type Storage interface {
	EnsureBucket(project, bucket, location string) error
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

// Runtime manages Spark nodes and workload containers.
type Runtime interface {
	Start(context.Context, *pb.Cluster, int) error
	Resize(context.Context, *pb.Cluster, int, int) error
	Stop(context.Context, string) error
	Prepare(context.Context, string, string, *pb.Cluster, Workload) (Execution, error)
}

type Execution interface {
	Run(context.Context, io.Writer) error
	Close()
}

type Options struct {
	Runtime    Runtime
	Storage    Storage
	MaxWorkers int
	Now        func() time.Time
	ID         func() string
}

type Service struct {
	pb.UnimplementedClusterControllerServer
	pb.UnimplementedJobControllerServer
	pb.UnimplementedBatchControllerServer
	pb.UnimplementedAutoscalingPolicyServiceServer
	pb.UnimplementedWorkflowTemplateServiceServer

	*lro.Store
	mu               sync.Mutex
	dbs              map[string]*sql.DB
	dir              string
	opts             Options
	ctx              context.Context
	close            context.CancelFunc
	wg               sync.WaitGroup
	active           map[string]context.CancelFunc
	batchOps         map[string]string
	operationChanged chan struct{}
}

func Open(dir string, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ID == nil {
		opts.ID = uuid.NewString
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{dir: dir, opts: opts, dbs: map[string]*sql.DB{}, ctx: ctx, close: cancel,
		active: map[string]context.CancelFunc{}, batchOps: map[string]string{}, operationChanged: make(chan struct{})}
	s.Store = &lro.Store{Table: "dataproc_operations", Lock: &s.mu, DB: s.db}
	return s
}

func (s *Service) Close() error {
	s.close()
	s.wg.Wait()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	return errors.Join(errs...)
}

func (s *Service) db(project string) (*sql.DB, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, invalid("%v", err)
	}
	if db := s.dbs[project]; db != nil {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.dir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "dataproc", []string{
		`CREATE TABLE dataproc_resources (
			kind TEXT NOT NULL, name TEXT NOT NULL, spec BLOB NOT NULL,
			PRIMARY KEY(kind, name)
		);
		CREATE TABLE dataproc_decommission (name TEXT PRIMARY KEY, timeout TEXT NOT NULL);
		CREATE TABLE dataproc_requests (name TEXT PRIMARY KEY, target TEXT NOT NULL);
		` + lro.Schema(s.Table),
	}); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

func invalid(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

var regionPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]{0,99}$`)

func parent(project, region string, list bool) (string, error) {
	if gcplocal.ValidateProjectID(project) != nil || !(regionPattern.MatchString(region) || list && region == "-") {
		return "", invalid("Invalid project or region: %q, %q.", project, region)
	}
	return "projects/" + project + "/locations/" + region, nil
}

func resource(p, kind, id string) (string, error) {
	if !idPattern.MatchString(id) {
		return "", invalid("Invalid %s ID %q.", kind, id)
	}
	return p + "/" + kind + "/" + id, nil
}

func parseName(name, kind string) (string, string, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[0] != "projects" || (p[2] != "locations" && p[2] != "regions") || p[4] != kind {
		return "", "", invalid("Invalid resource name %q.", name)
	}
	base, err := parent(p[1], p[3], false)
	return base, p[5], err
}

func projectOf(name string) string          { return strings.SplitN(name, "/", 3)[1] }
func regionOf(name string) string           { return strings.SplitN(name, "/", 5)[3] }
func now(s *Service) *timestamppb.Timestamp { return timestamppb.New(s.opts.Now()) }

type database interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

func save(db database, kind, name string, msg proto.Message) error {
	data, err := protojson.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO dataproc_resources VALUES(?,?,?) ON CONFLICT(kind,name) DO UPDATE SET spec=excluded.spec`, kind, name, data)
	return err
}

func get(db database, kind, name string, msg proto.Message) error {
	var data []byte
	err := db.QueryRow(`SELECT spec FROM dataproc_resources WHERE kind=? AND name=?`, kind, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "Resource %s was not found.", name)
	}
	if err != nil {
		return err
	}
	return protojson.Unmarshal(data, msg)
}

func remove(db database, kind, name string) error {
	result, err := db.Exec(`DELETE FROM dataproc_resources WHERE kind=? AND name=?`, kind, name)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return status.Errorf(codes.NotFound, "Resource %s was not found.", name)
	}
	return nil
}

func list[T proto.Message](db *sql.DB, kind, base string, newMessage func() T, match func(T) bool) ([]T, error) {
	prefix := base + "/"
	if strings.HasSuffix(base, "/-") {
		prefix = strings.TrimSuffix(base, "-")
	}
	rows, err := db.Query(`SELECT spec FROM dataproc_resources WHERE kind=? AND substr(name,1,length(?))=? ORDER BY name`, kind, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		m := newMessage()
		if err := protojson.Unmarshal(data, m); err != nil {
			return nil, err
		}
		if match == nil || match(m) {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func page[T any](items []T, size int32, token string) ([]T, string, error) {
	start := 0
	if token != "" {
		var err error
		start, err = strconv.Atoi(token)
		if err != nil || start < 0 || start > len(items) {
			return nil, "", invalid("Invalid page token.")
		}
	}
	if size < 0 {
		return nil, "", invalid("Page size must be nonnegative.")
	}
	if size == 0 {
		size = 100
	}
	end := start + min(int(size), len(items)-start)
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

func (s *Service) operation(base string, metadata proto.Message) (*opb.Operation, error) {
	m, err := anypb.New(metadata)
	if err != nil {
		return nil, err
	}
	return &opb.Operation{Name: base + "/operations/" + s.opts.ID(), Metadata: m}, nil
}

// launch starts detached work. The caller holds mu and has committed the initial
// resource and operation before the worker can publish further transitions.
func (s *Service) launch(key string, work func(context.Context)) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.active[key] = cancel
	s.wg.Go(func() {
		defer cancel()
		work(ctx)
	})
}

func (s *Service) finish(db *sql.DB, op *opb.Operation, result proto.Message, err error) {
	if op == nil {
		return
	}
	var failed *status.Status
	if err != nil {
		failed = status.FromContextError(err)
		if failed.Code() == codes.Unknown && status.Code(err) != codes.Unknown {
			failed = status.Convert(err)
		}
	}
	defer func() { close(s.operationChanged); s.operationChanged = make(chan struct{}) }()
	if err := s.FinishLocked(db, op, result, failed); err != nil {
		log.Printf("save Dataproc operation: %v", err)
	}
}

func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	pb.RegisterClusterControllerServer(g, s)
	pb.RegisterJobControllerServer(g, s)
	pb.RegisterBatchControllerServer(g, s)
	pb.RegisterAutoscalingPolicyServiceServer(g, s)
	pb.RegisterWorkflowTemplateServiceServer(g, s)
	opb.RegisterOperationsServer(g, s)
	h := &rest.Handler{}
	for _, f := range []protoreflect.FileDescriptor{
		pb.File_google_cloud_dataproc_v1_clusters_proto,
		pb.File_google_cloud_dataproc_v1_jobs_proto,
		pb.File_google_cloud_dataproc_v1_batches_proto,
		pb.File_google_cloud_dataproc_v1_autoscaling_policies_proto,
		pb.File_google_cloud_dataproc_v1_workflow_templates_proto,
	} {
		if err := h.Register(f.Services().Get(0), s); err != nil {
			return nil, err
		}
	}
	if err := s.RegisterRegionalREST(h, false); err != nil {
		return nil, err
	}
	methods := opb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	for _, location := range []string{"locations", "regions"} {
		base := "/v1/{name=projects/*/" + location + "/*/operations/*}"
		for method, rule := range map[protoreflect.Name]*annotations.HttpRule{
			"CancelOperation": {Pattern: &annotations.HttpRule_Post{Post: base + ":cancel"}, Body: "*"},
			"WaitOperation":   {Pattern: &annotations.HttpRule_Post{Post: base + ":wait"}, Body: "*"},
		} {
			if err := h.AddRule(methods.ByName(method), rule, s); err != nil {
				return nil, err
			}
		}
		if location == "regions" {
			if err := h.AddRule(methods.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: base}}, s); err != nil {
				return nil, err
			}
			if err := h.AddRule(methods.ByName("ListOperations"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/regions/*}/operations"}}, s); err != nil {
				return nil, err
			}
			if err := h.AddRule(methods.ByName("DeleteOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Delete{Delete: base}}, s); err != nil {
				return nil, err
			}
		}
	}
	return rest.Mux(g, h), nil
}

func normalizeOperation(name string) string {
	if p := strings.Split(name, "/"); len(p) == 6 && p[2] == "regions" {
		p[2] = "locations"
		return strings.Join(p, "/")
	}
	return name
}

func (s *Service) GetOperation(ctx context.Context, r *opb.GetOperationRequest) (*opb.Operation, error) {
	return s.Store.GetOperation(ctx, &opb.GetOperationRequest{Name: normalizeOperation(r.GetName())})
}

func (s *Service) WaitOperation(ctx context.Context, r *opb.WaitOperationRequest) (*opb.Operation, error) {
	return s.Store.WaitOperation(ctx, &opb.WaitOperationRequest{Name: normalizeOperation(r.GetName()), Timeout: r.GetTimeout()})
}

func (s *Service) ListOperations(ctx context.Context, r *opb.ListOperationsRequest) (*opb.ListOperationsResponse, error) {
	req := proto.CloneOf(r)
	req.Name = strings.Replace(req.Name, "/regions/", "/locations/", 1)
	return s.Store.ListOperations(ctx, req)
}

func (s *Service) DeleteOperation(ctx context.Context, r *opb.DeleteOperationRequest) (*emptypb.Empty, error) {
	name := normalizeOperation(r.GetName())
	op, err := s.GetOperation(ctx, &opb.GetOperationRequest{Name: name})
	if err != nil {
		return nil, err
	}
	if !op.Done {
		return nil, status.Error(codes.FailedPrecondition, "The operation has not finished.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(name))
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`DELETE FROM dataproc_operations WHERE name=?`, name)
	return &emptypb.Empty{}, err
}

func (s *Service) CancelOperation(ctx context.Context, r *opb.CancelOperationRequest) (*emptypb.Empty, error) {
	name := normalizeOperation(r.GetName())
	s.mu.Lock()
	defer s.mu.Unlock()
	if batch := s.batchOps[name]; batch != "" {
		return s.cancelBatchLocked(batch)
	}
	if cancel := s.active[name]; cancel != nil {
		cancel()
		return &emptypb.Empty{}, nil
	}
	return nil, status.Error(codes.FailedPrecondition, "Only active batch and workflow operations can be cancelled.")
}

func requestTarget(db database, key string) (string, error) {
	if key == "" {
		return "", nil
	}
	var target string
	err := db.QueryRow(`SELECT target FROM dataproc_requests WHERE name=?`, key).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return target, err
}

func saveRequest(db database, key, target string) error {
	if key == "" {
		return nil
	}
	_, err := db.Exec(`INSERT INTO dataproc_requests VALUES(?,?)`, key, target)
	return err
}

func requestKey(base, method, id string) string {
	if id == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/%s", base, method, id)
}

func transaction(db *sql.DB, f func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func operationByName(db database, name string) (*opb.Operation, error) {
	var data []byte
	if err := db.QueryRow(`SELECT spec FROM dataproc_operations WHERE name=?`, name).Scan(&data); err != nil {
		return nil, err
	}
	op := new(opb.Operation)
	return op, protojson.Unmarshal(data, op)
}

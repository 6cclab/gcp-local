// Package bigtable serves Cloud Bigtable: Google's Bigtable emulator in
// Docker for data and table administration, and gcp-local's own Instance
// Admin API (instances, clusters, app profiles, IAM) for IaC, which the
// emulator lacks.
//
// Rows, reads and table administration are the emulator's; gcp-local
// proxies them. The emulator starts with the first request for them, so a
// stack that doesn't use Bigtable doesn't pay for it. It keeps everything in
// memory: gcp-local records each table's schema (column families, garbage
// collection rules, deletion protection) and creates the tables again when
// the emulator starts. Rows are saved to a file a few seconds after a write
// and when gcp-local stops, and loaded back after the tables are created
// (rows.go).
package bigtable

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultImage is the Cloud SDK image with the Bigtable emulator (the one
// the Firestore emulator comes in, so one image serves both). The smaller
// images that carry cbtemulator alone aren't published by Google.
const DefaultImage = "gcr.io/google.com/cloudsdktool/google-cloud-cli:594.0.1-emulators"

const (
	emulatorBin  = "/google-cloud-sdk/platform/bigtable-emulator/cbtemulator"
	emulatorPort = "9000"
	// startWait caps how long a request waits for the emulator to start.
	startWait = 3 * time.Minute
)

const migrationKey = "bigtable"

// migrations is the Bigtable schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE bt_instances (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE bt_clusters (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE bt_app_profiles (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE bt_tables (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
` + lro.Schema("bt_operations"), gcplocal.RecordSchema, changeSchema}

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime containers.Runtime
	// Image replaces DefaultImage.
	Image string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// SaveDelay is how long after a write an instance's rows are saved;
	// zero means DefaultSaveDelay.
	SaveDelay time.Duration
}

// Service is the Bigtable emulator and the Instance Admin API.
type Service struct {
	adminpb.UnimplementedBigtableInstanceAdminServer
	*lro.Store

	opts     Options
	stateDir string
	stateKey string

	mu  sync.Mutex
	dbs map[string]*sql.DB

	// The emulator: ready closes once it answers (addr set) or fails to
	// start (startErr set).
	startOnce sync.Once
	requested atomic.Bool // something asked for the emulator
	ready     chan struct{}
	addr      string
	startErr  error
	conn      *grpc.ClientConn // to the emulator, once ready
	tables    adminpb.BigtableTableAdminClient
	// syncMu serializes recording a table, so two calls can't save an older
	// read after a newer one.
	syncMu     sync.Mutex
	resourceMu sync.Mutex
	writeMu    sync.Mutex
	changeMu   sync.Mutex
	changed    chan struct{}

	// Rows: the instances written since they were saved, those whose saved
	// rows couldn't be loaded (and so aren't overwritten), and a lock that
	// keeps saves of rows one at a time.
	dirty  *gcplocal.Dirty
	noSave map[string]bool
	rowsMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens the service. The emulator starts with the first request for
// data or tables, which waits for it.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.SaveDelay == 0 {
		opts.SaveDelay = DefaultSaveDelay
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dirty:  &gcplocal.Dirty{Delay: opts.SaveDelay, Now: opts.Now},
		noSave: map[string]bool{},
		dbs:    map[string]*sql.DB{}, ready: make(chan struct{}), ctx: ctx, cancel: cancel,
	}
	s.Store = &lro.Store{Table: "bt_operations", Lock: &s.mu, DB: s.db}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.saveLoop()
	}()
	return s, nil
}

// KindBigtable labels the emulator's container.
const KindBigtable = "bigtable"

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindBigtable}
}

func (s *Service) containerName() string { return "gcp-local-bigtable-" + s.stateKey }

// db returns a project's database. Callers hold s.mu.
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

// Close saves the rows written since they were saved, stops the emulator and
// closes the databases.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	if s.emulatorAddr() != "" {
		s.saveRows(context.Background(), true)
		s.conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.Stop(ctx, s.containerName())
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// emulatorAddr is the running emulator's host:port, or "".
func (s *Service) emulatorAddr() string {
	select {
	case <-s.ready:
		return s.addr
	default:
		return ""
	}
}

// wait starts the emulator if it isn't yet, waits for it, and returns its
// address or why it isn't running.
func (s *Service) wait(ctx context.Context) (string, error) {
	s.requested.Store(true)
	s.startOnce.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() != nil { // closing: Close may be waiting on wg
			s.startErr = errors.New("gcp-local is stopping")
			close(s.ready)
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.start()
		}()
	})
	select {
	case <-s.ready:
		if s.startErr != nil {
			return "", s.startErr
		}
		return s.addr, nil
	case <-ctx.Done():
		return "", errors.New("Bigtable is still starting. The first start pulls the emulator image, which can take a few minutes")
	}
}

// start pulls the image, starts the emulator and creates the recorded tables.
func (s *Service) start() {
	addr, err := s.startEmulator()
	if err != nil {
		if s.ctx.Err() == nil {
			log.Printf("bigtable: %v", err)
		}
		s.startErr = fmt.Errorf("Bigtable isn't running: %v", err)
		close(s.ready)
		return
	}
	s.addr = addr
	close(s.ready)
}

func (s *Service) startEmulator() (string, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", errors.New("no container runtime is set up")
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return "", fmt.Errorf("the emulator image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	addr, err := rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: emulatorPort,
		Command: []string{emulatorBin},
		Args:    []string{"-host", "0.0.0.0", "-port", emulatorPort},
		Labels:  s.containerLabels(),
	})
	if err != nil {
		return "", fmt.Errorf("the emulator couldn't start: %v", err)
	}
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return "", err
	}
	tables := adminpb.NewBigtableTableAdminClient(conn)
	// The container answers once the emulator listens: ask for tables
	// until it does.
	backstop := time.NewTimer(2 * time.Minute)
	defer backstop.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		_, err := tables.ListTables(ctx, &adminpb.ListTablesRequest{Parent: "projects/gcp-local/instances/gcp-local"})
		cancel()
		if err == nil {
			break
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			conn.Close()
			return "", errors.New("the emulator didn't answer within 2 minutes")
		case <-s.ctx.Done():
			conn.Close()
			return "", s.ctx.Err()
		}
	}
	s.conn, s.tables = conn, tables
	s.addr = addr // read by others only once ready is closed
	s.replayTables()
	s.loadRows(s.ctx)
	return addr, nil
}

// ---- Proxy ----

// Handler serves the Bigtable port: the Instance Admin API and operations
// (gRPC, and REST under /v2/) here, and everything else (data and table
// administration, gRPC) by the emulator. The HTTP server must accept
// unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	adminpb.RegisterBigtableInstanceAdminServer(g, s)
	registerDataProxy(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	// What isn't ours goes to the emulator, message by message: a gRPC-level
	// proxy keeps the status and trailers as the emulator sent them.
	proxy := grpc.NewServer(grpc.UnknownServiceHandler(s.proxyStream), grpc.ForceServerCodecV2(rawCodec{}))

	r := &rest.Handler{}
	if err := r.Register(adminpb.File_google_bigtable_admin_v2_bigtable_instance_admin_proto.Services().ByName("BigtableInstanceAdmin"), s); err != nil {
		return nil, err
	}
	// Operations are polled under the instance they belong to.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	if err := r.AddRule(ops.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v2/{name=projects/*/instances/*/operations/*}"}}, s.Store); err != nil {
		return nil, err
	}
	table := &tableAdminServer{s: s}
	if err := r.RegisterLocal(g, adminpb.BigtableTableAdmin_ServiceDesc,
		adminpb.File_google_bigtable_admin_v2_bigtable_table_admin_proto.Services().ByName("BigtableTableAdmin"), table,
		"GetIamPolicy", "SetIamPolicy", "TestIamPermissions",
		"CreateBackup", "CopyBackup", "GetBackup", "ListBackups", "UpdateBackup", "DeleteBackup", "RestoreTable",
		"SnapshotTable", "GetSnapshot", "ListSnapshots", "DeleteSnapshot", "CreateTableFromSnapshot",
		"CreateAuthorizedView", "GetAuthorizedView", "ListAuthorizedViews", "UpdateAuthorizedView", "DeleteAuthorizedView",
		"CreateSchemaBundle", "GetSchemaBundle", "ListSchemaBundles", "UpdateSchemaBundle", "DeleteSchemaBundle",
		"CreateTable", "GetTable", "ListTables", "UpdateTable", "DeleteTable"); err != nil {
		return nil, err
	}
	api := rest.Mux(g, r)
	localMethods := map[string]bool{}
	for service, info := range g.GetServiceInfo() {
		for _, method := range info.Methods {
			localMethods["/"+service+"/"+method.Name] = true
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !isGRPC(req) {
			api.ServeHTTP(w, req)
			return
		}
		if localMethods[req.URL.Path] {
			g.ServeHTTP(w, req)
			return
		}
		proxy.ServeHTTP(w, req)
	}), nil
}

func isGRPC(r *http.Request) bool {
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// frame is a message the proxy passes on without reading it.
type frame struct{ payload []byte }

// rawCodec carries messages as bytes.
type rawCodec struct{}

func (rawCodec) Marshal(v any) (mem.BufferSlice, error) {
	return mem.BufferSlice{mem.SliceBuffer(v.(*frame).payload)}, nil
}

func (rawCodec) Unmarshal(data mem.BufferSlice, v any) error {
	v.(*frame).payload = data.Materialize()
	return nil
}

func (rawCodec) Name() string { return "proto" }

const tableAdmin = "/google.bigtable.admin.v2.BigtableTableAdmin/"

// proxyStream passes one call to the emulator, starting it if needed. Table
// administration calls are read on the way: a table is recorded once the
// emulator has answered, before the client sees the end of the call.
func (s *Service) proxyStream(_ any, ss grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(ss)
	ctx := ss.Context()

	var first *frame // the request, read ahead for table administration calls
	var changes string
	if strings.HasPrefix(method, tableAdmin) {
		first = &frame{}
		if err := ss.RecvMsg(first); err != nil {
			return err
		}
		var err error
		if changes, err = s.checkTableCall(strings.TrimPrefix(method, tableAdmin), first.payload); err != nil {
			return err
		}
	}

	wctx, cancel := context.WithTimeout(ctx, startWait)
	_, err := s.wait(wctx)
	cancel()
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}

	// Rows written are saved shortly after: marked when the call starts, and
	// again when it ends, in case a save came in between.
	md, _ := metadata.FromIncomingContext(ctx)
	if inst, write := writtenInstance(method, md, changes); write {
		s.writeTo(inst)
		defer s.writeTo(inst)
	}
	return relay(ss, s.conn, method, first, func() {
		if changes != "" {
			s.syncTable(changes)
		}
	})
}

// relay passes a call to conn: first is the request when it has been read
// already, and finished runs once the emulator has answered, before the
// client sees the end of the call.
func relay(ss grpc.ServerStream, conn *grpc.ClientConn, method string, first *frame, finished func()) error {
	ctx := ss.Context()
	cctx, cancel := context.WithCancel(metadata.NewOutgoingContext(ctx, passable(metadata.MD{}, ctx)))
	defer cancel()
	cs, err := conn.NewStream(cctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, method, grpc.ForceCodecV2(rawCodec{}))
	if err != nil {
		return status.Errorf(codes.Unavailable, "The Bigtable emulator didn't answer: %v", err)
	}

	// Requests to the emulator in the background; responses back here.
	go func() {
		m := first
		for {
			if m == nil {
				m = &frame{}
				if err := ss.RecvMsg(m); err != nil {
					if err == io.EOF {
						cs.CloseSend()
					} else {
						cancel() // the client went away
					}
					return
				}
			}
			if err := cs.SendMsg(m); err != nil {
				return // the response side reports why
			}
			m = nil
		}
	}()
	sentHeader := false
	for {
		m := &frame{}
		err := cs.RecvMsg(m)
		if err != nil {
			if md, herr := cs.Header(); herr == nil && !sentHeader {
				ss.SetHeader(passable(md, nil))
			}
			ss.SetTrailer(passable(cs.Trailer(), nil))
			if finished != nil {
				finished()
			}
			if err == io.EOF {
				return nil
			}
			return err // the emulator's own status passes through
		}
		if !sentHeader {
			md, _ := cs.Header()
			ss.SendHeader(passable(md, nil))
			sentHeader = true
		}
		if err := ss.SendMsg(m); err != nil {
			return err
		}
	}
}

// passable returns the metadata worth passing on: not HTTP/2 or gRPC
// protocol headers, which each side sets for itself. With from set, it's the
// incoming metadata of that context.
func passable(md metadata.MD, from context.Context) metadata.MD {
	if from != nil {
		md, _ = metadata.FromIncomingContext(from)
	}
	out := metadata.MD{}
	for k, v := range md {
		switch {
		case strings.HasPrefix(k, ":"), strings.HasPrefix(k, "grpc-"):
		case k == "content-type", k == "content-length", k == "te", k == "user-agent", k == "date":
		default:
			out[k] = v
		}
	}
	return out
}

// ---- Table administration ----

// checkTableCall reads a table administration request. It returns the
// table the call may change (empty for calls that change none) and fails a
// CreateTable in an instance that doesn't exist, as Bigtable does.
func (s *Service) checkTableCall(method string, body []byte) (string, error) {
	var msg proto.Message
	switch method {
	case "CreateTable":
		msg = &adminpb.CreateTableRequest{}
	case "ModifyColumnFamilies":
		msg = &adminpb.ModifyColumnFamiliesRequest{}
	case "UpdateTable":
		msg = &adminpb.UpdateTableRequest{}
	case "DeleteTable":
		msg = &adminpb.DeleteTableRequest{}
	case "DropRowRange":
		msg = &adminpb.DropRowRangeRequest{}
	default:
		return "", nil
	}
	if proto.Unmarshal(body, msg) != nil {
		return "", nil // the emulator answers what it can't read
	}
	switch m := msg.(type) {
	case *adminpb.CreateTableRequest:
		inst, err := parseInstance(m.Parent)
		if err != nil {
			return "", nil
		}
		if found, err := s.instanceExists(inst); err == nil && !found {
			return "", status.Errorf(codes.NotFound, "Instance %s not found. Create it first, with Terraform or the Instance Admin API.", m.Parent)
		}
		return m.Parent + "/tables/" + m.TableId, nil
	case *adminpb.ModifyColumnFamiliesRequest:
		return m.Name, nil
	case *adminpb.UpdateTableRequest:
		return m.GetTable().GetName(), nil
	case *adminpb.DeleteTableRequest:
		return m.Name, nil
	case *adminpb.DropRowRangeRequest:
		return m.Name, nil
	}
	return "", nil
}

func (s *Service) instanceExists(n instanceName) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return false, err
	}
	return load(db, "bt_instances", n.String(), &adminpb.Instance{})
}

// syncTable records a table's schema as the emulator holds it now, or forgets
// the table when the emulator no longer has it.
func (s *Service) syncTable(name string) {
	t, ok := parseTable(name)
	if !ok || s.tables == nil {
		return
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	tbl, err := s.tables.GetTable(ctx, &adminpb.GetTableRequest{Name: name, View: adminpb.Table_FULL})
	s.mu.Lock()
	defer s.mu.Unlock()
	db, dberr := s.db(t.Project)
	if dberr != nil {
		return
	}
	switch status.Code(err) {
	case codes.OK:
		tbl.ClusterStates = nil // the emulator has no clusters of its own
		if err := save(db, "bt_tables", name, tbl); err != nil {
			log.Printf("bigtable: record table %s: %v", name, err)
		}
	case codes.NotFound:
		db.Exec(`DELETE FROM bt_tables WHERE name = ?`, name)
	default:
		log.Printf("bigtable: read table %s: %v", name, err)
	}
}

// replayTables creates the recorded tables in a fresh emulator.
func (s *Service) replayTables() {
	s.mu.Lock()
	projects, err := gcplocal.ListProjects(s.stateDir)
	var recorded []*adminpb.Table
	for _, p := range projects {
		db, dberr := s.db(p)
		if dberr != nil {
			err = dberr
			continue
		}
		ts, lerr := list(db, "bt_tables", "projects/", func() *adminpb.Table { return &adminpb.Table{} })
		if lerr != nil {
			err = lerr
		}
		recorded = append(recorded, ts...)
	}
	s.mu.Unlock()
	if err != nil {
		log.Printf("bigtable: read recorded tables: %v", err)
	}
	for _, t := range recorded {
		parent, id, _ := strings.Cut(t.Name, "/tables/")
		ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		_, err := s.tables.CreateTable(ctx, &adminpb.CreateTableRequest{Parent: parent, TableId: id, Table: &adminpb.Table{
			ColumnFamilies: t.ColumnFamilies, Granularity: t.Granularity, DeletionProtection: t.DeletionProtection,
		}})
		cancel()
		if err != nil {
			log.Printf("bigtable: create table %s again: %v", t.Name, err)
		}
	}
}

// dropTables removes an instance's tables from the emulator, if it runs.
func (s *Service) dropTables(tables []*adminpb.Table) {
	if s.emulatorAddr() == "" || s.tables == nil {
		return
	}
	for _, t := range tables {
		ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		if t.DeletionProtection { // an instance goes with its protected tables
			s.tables.UpdateTable(ctx, &adminpb.UpdateTableRequest{
				Table:      &adminpb.Table{Name: t.Name},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"deletion_protection"}},
			})
		}
		s.tables.DeleteTable(ctx, &adminpb.DeleteTableRequest{Name: t.Name})
		cancel()
	}
}

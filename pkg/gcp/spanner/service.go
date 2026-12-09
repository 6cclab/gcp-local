// Package spanner runs Google's Cloud Spanner emulator in Docker behind
// gcp-local's Spanner port, and adds what the emulator lacks: IAM
// policies on instances and databases, and instances, databases and their
// schema that survive a restart.
//
// Data, queries, transactions and the instance and database admin APIs are
// the emulator's own; gcp-local proxies gRPC (for the client libraries)
// and REST (for Terraform) to it. The emulator starts with the first
// request, so a stack that doesn't use Spanner doesn't pay for it. It keeps
// everything in memory. So that instances and databases outlast it,
// gcp-local records them (with each database's DDL) after every admin
// write, and creates them again when the emulator starts. Rows are saved to
// a file a few seconds after a write and when gcp-local stops, and loaded
// back after the databases are created (rows.go).
package spanner

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultImage is the emulator image, pinned so every run uses the same
// emulator.
const DefaultImage = "gcr.io/cloud-spanner-emulator/emulator:1.5.59"

// The emulator's ports in its container: gRPC, and REST.
const (
	grpcPort = "9010"
	restPort = "9020"
)

// KindSpanner labels the emulator's container.
const KindSpanner = "spanner"

const migrationKey = "spanner"

// migrations is the Spanner schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE spanner_instances (
	name TEXT PRIMARY KEY, -- projects/P/instances/I
	spec TEXT NOT NULL     -- instancepb.Instance, as JSON
);
CREATE TABLE spanner_databases (
	name TEXT PRIMARY KEY, -- projects/P/instances/I/databases/D
	spec TEXT NOT NULL     -- dbSpec, as JSON
);
`, lro.Schema("spanner_operations"), gcplocal.RecordSchema}

// dbSpec is what gcp-local keeps of a database: enough to create it again.
type dbSpec struct {
	Dialect string   `json:"dialect"`
	DDL     []string `json:"ddl"`
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime containers.Runtime
	// Image replaces DefaultImage.
	Image string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// SaveDelay is how long after a write a database's rows are saved; zero
	// means DefaultSaveDelay.
	SaveDelay time.Duration
}

// Service is the Spanner emulator and what gcp-local adds to it.
type Service struct {
	opts     Options
	stateDir string
	stateKey string

	mu  sync.Mutex
	dbs map[string]*sql.DB
	ops *lro.Store // the operations of UpdateInstance

	// snapMu keeps the saves of the emulator's state in order.
	maintenanceMu sync.Mutex
	snapMu        sync.Mutex

	// Rows: the databases written since they were saved, those whose saved
	// rows couldn't be loaded (and so aren't overwritten), and a lock that
	// keeps saves of rows one at a time.
	dirty  *gcplocal.Dirty
	noSave map[string]bool
	rowsMu sync.Mutex

	// The emulator: ready closes once it answers (addresses and clients
	// set) or fails to start (startErr set).
	startOnce sync.Once
	ready     chan struct{}
	grpcAddr  string
	restAddr  string
	startErr  error
	conn      *grpc.ClientConn
	instances instancepb.InstanceAdminClient
	databases databasepb.DatabaseAdminClient
	client    *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens the service. The emulator starts with the first request,
// which waits for it.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.SaveDelay == 0 {
		opts.SaveDelay = DefaultSaveDelay
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dirty:  &gcplocal.Dirty{Delay: opts.SaveDelay, Now: opts.Now},
		noSave: map[string]bool{},
		dbs:    map[string]*sql.DB{}, ready: make(chan struct{}),
		client: &http.Client{Timeout: time.Minute}, ctx: ctx, cancel: cancel,
	}
	s.ops = &lro.Store{Table: "spanner_operations", Lock: &s.mu, DB: s.db}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels()) // a leftover from an earlier run
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.saveLoop()
	}()
	return s, nil
}

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindSpanner}
}

func (s *Service) containerName() string { return "gcp-local-spanner-" + s.stateKey }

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

// projectDB is db, for callers that don't hold s.mu.
func (s *Service) projectDB(project string) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db(project)
}

// Close saves the rows written since they were saved, then stops the
// emulator.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	if s.emulatorRunning() {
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

func (s *Service) emulatorRunning() bool {
	select {
	case <-s.ready:
		return s.startErr == nil
	default:
		return false
	}
}

// wait starts the emulator if it isn't running, waits for it, and returns
// why it isn't running, if so.
func (s *Service) wait(ctx context.Context) error {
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
		return s.startErr
	case <-ctx.Done():
		return errors.New("Spanner is still starting. The first start pulls the emulator image, which can take a few minutes")
	}
}

// start pulls the image, starts the emulator, and creates the recorded
// instances and databases in it.
func (s *Service) start() {
	err := s.startEmulator()
	if err == nil {
		err = s.restore(s.ctx)
	}
	if err != nil {
		if s.ctx.Err() == nil {
			log.Printf("spanner: %v", err)
		}
		s.startErr = fmt.Errorf("Spanner isn't running: %v", err)
		if s.conn != nil {
			s.conn.Close()
		}
	}
	close(s.ready)
}

func (s *Service) startEmulator() error {
	rt := s.opts.Runtime
	if rt == nil {
		return errors.New("no container runtime is set up")
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return fmt.Errorf("the emulator image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	var err error
	s.grpcAddr, err = rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: grpcPort, ExtraPorts: []string{restPort},
		Labels: s.containerLabels(),
	})
	if err != nil {
		return fmt.Errorf("the emulator couldn't start: %v", err)
	}
	if s.restAddr, err = rt.HostPort(s.ctx, s.containerName(), restPort); err != nil {
		return fmt.Errorf("the emulator couldn't start: %v", err)
	}
	// The REST gateway answers once the emulator behind it does.
	backstop := time.NewTimer(2 * time.Minute)
	defer backstop.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if res, err := s.client.Get("http://" + s.restAddr + "/v1/projects/gcp-local/instances"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			return errors.New("the emulator didn't answer within 2 minutes")
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	s.conn, err = grpc.NewClient(s.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	s.instances = instancepb.NewInstanceAdminClient(s.conn)
	s.databases = databasepb.NewDatabaseAdminClient(s.conn)
	return nil
}

// ---- Keeping instances and databases ----

// restore creates the recorded instances and databases in the emulator.
func (s *Service) restore(ctx context.Context) error {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	for _, project := range projects {
		db, err := s.projectDB(project)
		if err != nil {
			return err
		}
		if err := s.restoreProject(ctx, db); err != nil {
			return fmt.Errorf("restore the Spanner instances of %s: %w", project, err)
		}
	}
	return nil
}

func (s *Service) restoreProject(ctx context.Context, db *sql.DB) error {
	rows, err := db.Query(`SELECT name, spec FROM spanner_instances ORDER BY name`)
	if err != nil {
		return err
	}
	type named struct{ name, spec string }
	var instances, databases []named
	for rows.Next() {
		var n named
		if err := rows.Scan(&n.name, &n.spec); err != nil {
			rows.Close()
			return err
		}
		instances = append(instances, n)
	}
	rows.Close()
	if rows, err = db.Query(`SELECT name, spec FROM spanner_databases ORDER BY name`); err != nil {
		return err
	}
	for rows.Next() {
		var n named
		if err := rows.Scan(&n.name, &n.spec); err != nil {
			rows.Close()
			return err
		}
		databases = append(databases, n)
	}
	rows.Close()

	for _, n := range instances {
		inst := &instancepb.Instance{}
		if err := protojson.Unmarshal([]byte(n.spec), inst); err != nil {
			return err
		}
		parent, id, _ := splitName(n.name)
		// Output fields aren't part of a create request, and the emulator
		// reports both nodes and processing units but takes only one.
		inst.Config = emulatorConfig(projectOf(n.name))
		inst.Name, inst.State, inst.CreateTime, inst.UpdateTime, inst.EndpointUris = "", 0, nil, nil, nil
		if inst.ProcessingUnits%1000 == 0 {
			inst.ProcessingUnits = 0
		} else {
			inst.NodeCount = 0
		}
		op, err := s.instances.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: inst})
		if err == nil && op.GetError() != nil {
			err = errors.New(op.GetError().GetMessage())
		}
		if err != nil {
			return fmt.Errorf("create instance %s: %w", n.name, err)
		}
	}
	for _, n := range databases {
		var spec dbSpec
		if err := json.Unmarshal([]byte(n.spec), &spec); err != nil {
			return err
		}
		parent, id, _ := splitName(n.name)
		dialect := databasepb.DatabaseDialect(databasepb.DatabaseDialect_value[spec.Dialect])
		create := "CREATE DATABASE `" + id + "`"
		if dialect == databasepb.DatabaseDialect_POSTGRESQL {
			create = `CREATE DATABASE "` + id + `"`
		}
		op, err := s.databases.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: parent, CreateStatement: create, DatabaseDialect: dialect})
		if err == nil && op.GetError() != nil {
			err = errors.New(op.GetError().GetMessage())
		}
		if err == nil && len(spec.DDL) > 0 {
			op, err = s.databases.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: n.name, Statements: spec.DDL})
			if err == nil && op.GetError() != nil {
				err = errors.New(op.GetError().GetMessage())
			}
		}
		if err != nil {
			return fmt.Errorf("create database %s: %w", n.name, err)
		}
		if err := s.loadRows(ctx, n.name, spec.DDL, dialect == databasepb.DatabaseDialect_POSTGRESQL); err != nil {
			log.Printf("spanner: couldn't load the saved rows of %s: %v. gcp-local leaves %s as it is while it runs. Fix or delete that file, then restart gcp-local.", n.name, err, s.rowsFile(n.name))
			s.blockSaves(n.name)
		}
	}
	return nil
}

func (s *Service) rowsFile(db string) string {
	path, _ := s.rowsPath(db)
	return path
}

// record saves a project's instances and databases, as the emulator has them
// now, replacing what was saved. A resource that's gone loses its IAM policy.
func (s *Service) record(ctx context.Context, project string) error {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	parent := "projects/" + project
	old, err := s.recordedInstances(project)
	if err != nil {
		return err
	}
	insts := map[string]string{}
	dbs := map[string]string{}
	var pageToken string
	for {
		res, err := s.instances.ListInstances(ctx, &instancepb.ListInstancesRequest{Parent: parent, PageToken: pageToken})
		if err != nil {
			return err
		}
		for _, inst := range res.Instances {
			// What's recorded of an instance stays: it may have been updated,
			// which the emulator's copy doesn't show.
			if _, ok := old[inst.Name]; !ok {
				spec, err := protojson.Marshal(inst)
				if err != nil {
					return err
				}
				old[inst.Name] = string(spec)
			}
			insts[inst.Name] = old[inst.Name]
			if err := s.recordDatabases(ctx, inst.Name, dbs); err != nil {
				return err
			}
		}
		if pageToken = res.NextPageToken; pageToken == "" {
			break
		}
	}

	db, err := s.projectDB(project)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gone []string
	oldDBs := map[string]string{}
	for _, table := range []string{"spanner_instances", "spanner_databases"} {
		rows, err := tx.Query(`SELECT name, spec FROM ` + table)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name, spec string
			rows.Scan(&name, &spec)
			if table == "spanner_databases" {
				oldDBs[name] = spec
			}
			if _, ok := insts[name]; !ok {
				if _, ok := dbs[name]; !ok {
					gone = append(gone, name)
				}
			}
		}
		rows.Close()
		if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
			return err
		}
	}
	for name, spec := range insts {
		if _, err := tx.Exec(`INSERT INTO spanner_instances (name, spec) VALUES (?, ?)`, name, spec); err != nil {
			return err
		}
	}
	for name, spec := range dbs {
		if _, err := tx.Exec(`INSERT INTO spanner_databases (name, spec) VALUES (?, ?)`, name, spec); err != nil {
			return err
		}
	}
	for _, name := range gone {
		if err := gcplocal.DeleteResourceTree(tx, name); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, name := range gone {
		s.forgetRows(name)
	}
	// A schema change can leave saved rows that no longer fit (a dropped
	// column or table): save them again.
	for name, spec := range dbs {
		if oldDBs[name] != spec {
			s.writeTo(name)
		}
	}
	return nil
}

// recordedInstances reads a project's recorded instances: name and JSON.
func (s *Service) recordedInstances(project string) (map[string]string, error) {
	db, err := s.projectDB(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name, spec FROM spanner_instances`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, spec string
		if err := rows.Scan(&name, &spec); err != nil {
			return nil, err
		}
		out[name] = spec
	}
	return out, rows.Err()
}

// recordDatabases adds an instance's databases, as JSON dbSpecs, to dbs.
func (s *Service) recordDatabases(ctx context.Context, instance string, dbs map[string]string) error {
	var pageToken string
	for {
		res, err := s.databases.ListDatabases(ctx, &databasepb.ListDatabasesRequest{Parent: instance, PageToken: pageToken})
		if err != nil {
			return err
		}
		for _, d := range res.Databases {
			ddl, err := s.databases.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: d.Name})
			if err != nil {
				return err
			}
			spec, _ := json.Marshal(dbSpec{Dialect: d.DatabaseDialect.String(), DDL: ddl.Statements})
			dbs[d.Name] = string(spec)
		}
		if pageToken = res.NextPageToken; pageToken == "" {
			return nil
		}
	}
}

// ---- Summaries, for the console ----

// InstanceSummary is an instance and its databases.
type InstanceSummary struct {
	ID, Config, Capacity string
	Databases            []DatabaseSummary
}

// DatabaseSummary is one database.
type DatabaseSummary struct {
	ID      string
	Dialect string // "GoogleSQL" or "PostgreSQL"
	Tables  int
}

// Summaries lists a project's instances and databases, as recorded.
func (s *Service) Summaries(project string) ([]InstanceSummary, error) {
	db, err := s.projectDB(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name, spec FROM spanner_instances ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []InstanceSummary
	byName := map[string]int{}
	for rows.Next() {
		var name, spec string
		if err := rows.Scan(&name, &spec); err != nil {
			rows.Close()
			return nil, err
		}
		inst := &instancepb.Instance{}
		if err := protojson.Unmarshal([]byte(spec), inst); err != nil {
			continue
		}
		_, id, _ := splitName(name)
		sum := InstanceSummary{ID: id, Config: lastSegment(inst.Config)}
		if inst.NodeCount > 0 {
			sum.Capacity = fmt.Sprintf("%d nodes", inst.NodeCount)
		} else {
			sum.Capacity = fmt.Sprintf("%d processing units", inst.ProcessingUnits)
		}
		byName[name] = len(out)
		out = append(out, sum)
	}
	rows.Close()
	if rows, err = db.Query(`SELECT name, spec FROM spanner_databases ORDER BY name`); err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, spec string
		if err := rows.Scan(&name, &spec); err != nil {
			return nil, err
		}
		var d dbSpec
		if json.Unmarshal([]byte(spec), &d) != nil {
			continue
		}
		parent, id, _ := splitName(name)
		i, ok := byName[parent]
		if !ok {
			continue
		}
		sum := DatabaseSummary{ID: id, Dialect: "GoogleSQL"}
		if d.Dialect == databasepb.DatabaseDialect_POSTGRESQL.String() {
			sum.Dialect = "PostgreSQL"
		}
		for _, stmt := range d.DDL {
			if strings.HasPrefix(stmt, "CREATE TABLE") {
				sum.Tables++
			}
		}
		out[i].Databases = append(out[i].Databases, sum)
	}
	return out, rows.Err()
}

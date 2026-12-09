// Package alloydb emulates AlloyDB. The AlloyDB Admin API (v1, gRPC and REST)
// keeps clusters, instances, users and backups; a cluster's PRIMARY instance
// runs a real PostgreSQL server in a Docker container, and clients connect to
// the host port the instance reports (the AlloyDB Auth Proxy and connectors
// aren't emulated).
//
// A cluster's data lives in the project's state directory, so it survives
// deleting the primary instance and restarting gcp-local: gcp-local stops
// the servers when it stops and starts them again when it starts. READ_POOL
// instances are records that answer with the primary's address; no second
// server replicates it.
package alloydb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "alloydb"

// migrations is the AlloyDB schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE alloydb_clusters (
	name             TEXT PRIMARY KEY,
	spec             TEXT NOT NULL,
	port             INTEGER NOT NULL DEFAULT 0,
	admin_password   TEXT NOT NULL,
	initial_password TEXT NOT NULL DEFAULT ''
);
CREATE TABLE alloydb_instances (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE alloydb_backups (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
` + lro.Schema("alloydb_operations"), `
CREATE TABLE alloydb_cas (
  uid TEXT PRIMARY KEY,
  cert BLOB NOT NULL,
  key BLOB NOT NULL
);`, `
CREATE TABLE alloydb_switchovers (
  source TEXT PRIMARY KEY,
  destination TEXT NOT NULL
);`}

// KindAlloyDB labels the containers of AlloyDB clusters.
const KindAlloyDB = "alloydb"

const (
	postgresPort = "5432"
	stoppedMsg   = "gcp-local stopped before this finished. Try again."
	// dataNote is the annotation of a backup that holds no data.
	dataNote = "gcp-local.dev/data"
)

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime containers.Runtime
	Storage postgres.ObjectStore
	Tokens  *iamcheck.Tokens
	Allowed func(member, permission, resource string) bool
	// Dial connects to a server; nil opens a real connection.
	Dial Dial
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// StartTimeout is how long a new server may take to accept logins; zero
	// means three minutes.
	StartTimeout time.Duration
}

// Service is the AlloyDB Admin API and the servers it runs.
type Service struct {
	alloydbpb.UnimplementedAlloyDBAdminServer
	*lro.Store

	topology     sync.Mutex
	networkMu    sync.Mutex
	networkReady bool
	opts         Options
	stateDir     string
	stateKey     string
	iamKey       string

	mu        sync.Mutex
	dbs       map[string]*sql.DB
	runs      map[string]*run // by cluster name
	targets   map[string]connectorTarget
	connector net.Listener

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// run is a cluster's server, starting or running.
type run struct {
	cancel context.CancelFunc
	// ready closes once the server accepts logins or has failed to start;
	// addr and pg, or err, are set before.
	ready      chan struct{}
	addr       string
	clientAddr string
	nodes      []string
	next       atomic.Uint64
	pg         Postgres
	err        error
}

func (r *run) isReady() bool {
	if r == nil {
		return false
	}
	select {
	case <-r.ready:
		return r.err == nil
	default:
		return false
	}
}

// failed is why the server didn't start, once it's known.
func (r *run) failed() error {
	select {
	case <-r.ready:
		return r.err
	default:
		return nil
	}
}

// Open opens the service and starts the servers of the clusters that have a
// primary instance. Operations and resources that gcp-local stopped in the
// middle of are finished or removed.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Dial == nil {
		opts.Dial = dial
	}
	if opts.StartTimeout == 0 {
		opts.StartTimeout = 3 * time.Minute
	}
	if opts.Tokens == nil {
		opts.Tokens = iamcheck.NewTokens(opts.Now, nil)
	}
	iamKey, err := loadIAMKey(stateDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{opts: opts, stateDir: stateDir, iamKey: iamKey, stateKey: local.StateKey(stateDir), dbs: map[string]*sql.DB{}, runs: map[string]*run{}, targets: map[string]connectorTarget{}, ctx: ctx, cancel: cancel}
	s.Store = &lro.Store{Table: "alloydb_operations", Lock: &s.mu, DB: s.db}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		cancel()
		return nil, err
	}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.labels())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		if err := s.recoverLocked(p); err != nil {
			s.closeDBs()
			cancel()
			return nil, fmt.Errorf("load AlloyDB state for %s: %w", p, err)
		}
	}
	return s, nil
}

// recoverLocked settles what a previous run left behind in a project and
// starts the servers that were running.
func (s *Service) recoverLocked(project string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	if err := s.recoverSwitchoversLocked(db); err != nil {
		return err
	}
	open, err := s.UnfinishedLocked(db)
	if err != nil {
		return err
	}
	for _, op := range open {
		s.FinishLocked(db, op, nil, status.New(codes.Aborted, stoppedMsg))
	}
	insts, err := s.listInstancesLocked(db, "")
	if err != nil {
		return err
	}
	// Start primaries before their downstream clusters.
	slices.SortStableFunc(insts, func(a, b *alloydbpb.Instance) int {
		return int(a.InstanceType) - int(b.InstanceType)
	})
	started := map[string]bool{}
	for _, inst := range insts {
		cn, _, err := parseChild(inst.Name, "instances")
		if err != nil {
			continue
		}
		if inst.State == alloydbpb.Instance_CREATING {
			// Never finished being created: remove it.
			if _, err := db.Exec(`DELETE FROM alloydb_instances WHERE name = ?`, inst.Name); err != nil {
				return err
			}
			continue
		}
		if row, err := s.loadClusterLocked(cn); err == nil {
			s.targets[connectorDNS(inst.Uid)] = connectorTarget{name: inst.Name, uid: inst.Uid, clusterUID: row.c.Uid}
		}
		if inst.InstanceType != alloydbpb.Instance_READ_POOL && !started[cn.String()] {
			started[cn.String()] = true
			if row, err := s.loadClusterLocked(cn); err == nil {
				if err := s.recoverUpgrade(cn, row.c.DatabaseVersion); err != nil {
					return err
				}
				s.launch(cn, row, inst, nil)
			}
		}
	}
	for _, inst := range insts {
		if inst.State == alloydbpb.Instance_READY && inst.InstanceType == alloydbpb.Instance_READ_POOL {
			cn, _, _ := parseChild(inst.Name, "instances")
			if row, err := s.loadClusterLocked(cn); err == nil {
				s.launchPool(cn, row, inst, nil)
			}
		}
	}
	backups, err := s.listBackupsLocked(db, "")
	if err != nil {
		return err
	}
	for _, b := range backups {
		if b.State == alloydbpb.Backup_CREATING {
			if bn, err := parseBackup(b.Name); err == nil {
				if _, err := db.Exec(`DELETE FROM alloydb_backups WHERE name = ?`, b.Name); err != nil {
					return err
				}
				os.RemoveAll(s.backupDir(bn))
			}
		}
	}
	return nil
}

func (s *Service) labels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindAlloyDB}
}

func (s *Service) containerName(n clusterName) string {
	prefix := "gcp-local-alloydb-" + s.stateKey + "-"
	name := prefix + n.Project + "-" + n.Location + "-" + n.ID
	if len(name) > 63 {
		sum := sha256.Sum256([]byte(n.String()))
		return prefix + hex.EncodeToString(sum[:12])
	}
	return name
}

// clusterDir holds a cluster's data, in the state directory. It outlasts the
// primary instance, as a cluster's storage does.
func (s *Service) clusterDir(n clusterName) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, n.Project), "alloydb", n.Location, n.ID)
}

func (s *Service) backupDir(n backupName) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, n.Project), "alloydb-backups", n.Location, n.ID)
}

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
	s.dbs[project] = db
	return db, nil
}

func (s *Service) closeDBs() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Close stops the servers and closes the databases.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	if s.connector != nil {
		s.connector.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.pg != nil {
			r.pg.Close()
		}
	}
	if s.opts.Runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.StopAll(ctx, s.labels())
		if rt, ok := s.opts.Runtime.(postgres.NetworkRuntime); ok && s.networkReady {
			_ = rt.RemoveNetwork(ctx, s.networkName())
		}
		cancel()
	}
	return s.closeDBs()
}

// Handler serves the API (gRPC, and REST under /v1/).
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	alloydbpb.RegisterAlloyDBAdminServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{}
	if err := r.Register(alloydbpb.File_google_cloud_alloydb_v1_service_proto.Services().ByName("AlloyDBAdmin"), s); err != nil {
		return nil, err
	}
	if err := s.registerConnectors(g, r); err != nil {
		return nil, err
	} // AlloyDB's service config routes operations under /v1/.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations")
	for _, x := range []struct {
		method string
		rule   *annotations.HttpRule
	}{
		{"GetOperation", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}}},
		{"ListOperations", &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}}},
		{"WaitOperation", &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/operations/*}:wait"}, Body: "*"}},
	} {
		if err := r.AddRule(ops.Methods().ByName(protoreflect.Name(x.method)), x.rule, s.Store); err != nil {
			return nil, err
		}
	}
	return rest.Mux(g, r), nil
}

// ---- Stored state ----

// clusterRow is a stored cluster with what the API never shows.
type clusterRow struct {
	c *alloydbpb.Cluster
	// port is the host port the server published last time, asked for again
	// at the next start.
	port  int
	admin string
	// initialPassword is the initial user's, kept until the server is first
	// created with it.
	initialPassword string
}

func marshal(m proto.Message) string {
	b, _ := protojson.Marshal(m)
	return string(b)
}

type sqlWriter interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (s *Service) saveClusterLocked(db sqlWriter, r *clusterRow) error {
	_, err := db.Exec(`INSERT INTO alloydb_clusters (name, spec, port, admin_password, initial_password) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, port = excluded.port, admin_password = excluded.admin_password, initial_password = excluded.initial_password`,
		r.c.Name, marshal(r.c), r.port, r.admin, r.initialPassword)
	return err
}

func scanCluster(sc interface{ Scan(...any) error }) (*clusterRow, error) {
	r := &clusterRow{c: &alloydbpb.Cluster{}}
	var spec string
	if err := sc.Scan(&spec, &r.port, &r.admin, &r.initialPassword); err != nil {
		return nil, err
	}
	return r, protojson.Unmarshal([]byte(spec), r.c)
}

func (s *Service) loadClusterLocked(n clusterName) (*clusterRow, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	r, err := scanCluster(db.QueryRow(`SELECT spec, port, admin_password, initial_password FROM alloydb_clusters WHERE name = ?`, n.String()))
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Cluster %s doesn't exist.", n.ID)
	}
	return r, err
}

func (s *Service) listClustersLocked(db *sql.DB, prefix string) ([]*clusterRow, error) {
	rows, err := db.Query(`SELECT spec, port, admin_password, initial_password FROM alloydb_clusters WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*clusterRow
	for rows.Next() {
		r, err := scanCluster(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) saveInstanceLocked(db sqlWriter, inst *alloydbpb.Instance) error {
	_, err := db.Exec(`INSERT INTO alloydb_instances (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, inst.Name, marshal(inst))
	return err
}

func (s *Service) loadInstanceLocked(cn clusterName, id string) (*alloydbpb.Instance, error) {
	db, err := s.db(cn.Project)
	if err != nil {
		return nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM alloydb_instances WHERE name = ?`, cn.String()+"/instances/"+id).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Instance %s doesn't exist in cluster %s.", id, cn.ID)
	}
	inst := &alloydbpb.Instance{}
	if err != nil {
		return nil, err
	}
	return inst, protojson.Unmarshal([]byte(spec), inst)
}

// listInstancesLocked lists the instances whose names start with prefix.
func (s *Service) listInstancesLocked(db *sql.DB, prefix string) ([]*alloydbpb.Instance, error) {
	rows, err := db.Query(`SELECT spec FROM alloydb_instances WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*alloydbpb.Instance
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		inst := &alloydbpb.Instance{}
		if err := protojson.Unmarshal([]byte(spec), inst); err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, rows.Err()
}

// clusterInstancesLocked lists a cluster's instances.
func (s *Service) clusterInstancesLocked(cn clusterName) ([]*alloydbpb.Instance, error) {
	db, err := s.db(cn.Project)
	if err != nil {
		return nil, err
	}
	return s.listInstancesLocked(db, cn.String()+"/instances/")
}

// primaryLocked returns a cluster's PRIMARY instance, or nil.
func (s *Service) primaryLocked(cn clusterName) (*alloydbpb.Instance, error) {
	insts, err := s.clusterInstancesLocked(cn)
	for _, i := range insts {
		if i.InstanceType != alloydbpb.Instance_READ_POOL {
			return i, err
		}
	}
	return nil, err
}

func (s *Service) saveBackupLocked(db *sql.DB, b *alloydbpb.Backup) error {
	_, err := db.Exec(`INSERT INTO alloydb_backups (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, b.Name, marshal(b))
	return err
}

func (s *Service) loadBackupLocked(n backupName) (*alloydbpb.Backup, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM alloydb_backups WHERE name = ?`, n.String()).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Backup %s doesn't exist.", n.ID)
	}
	b := &alloydbpb.Backup{}
	if err != nil {
		return nil, err
	}
	return b, protojson.Unmarshal([]byte(spec), b)
}

func (s *Service) listBackupsLocked(db *sql.DB, prefix string) ([]*alloydbpb.Backup, error) {
	rows, err := db.Query(`SELECT spec FROM alloydb_backups WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*alloydbpb.Backup
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		b := &alloydbpb.Backup{}
		if err := protojson.Unmarshal([]byte(spec), b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func randomUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func mustAny(m proto.Message) *anypb.Any {
	a, _ := anypb.New(m)
	return a
}

func etagOf(m proto.Message) string {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

func cloneCluster(c *alloydbpb.Cluster) *alloydbpb.Cluster {
	return proto.Clone(c).(*alloydbpb.Cluster)
}
func cloneInstance(i *alloydbpb.Instance) *alloydbpb.Instance {
	return proto.Clone(i).(*alloydbpb.Instance)
}
func cloneBackup(b *alloydbpb.Backup) *alloydbpb.Backup { return proto.Clone(b).(*alloydbpb.Backup) }

// ---- Servers ----

// launch starts a cluster's server in the background and records it in
// s.runs. done, if set, is called once the server is up or has failed.
// Callers hold s.mu.
func (s *Service) launch(n clusterName, row *clusterRow, inst *alloydbpb.Instance, done func(error)) *run {
	var source *replicaSource
	if name := row.c.GetSecondaryConfig().GetPrimaryClusterName(); name != "" {
		cn, _ := parseCluster(name)
		source = &replicaSource{cn, row.admin, s.runs[name]}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	rn := &run{cancel: cancel, ready: make(chan struct{})}
	s.runs[n.String()] = rn
	version, port, admin, initialUser, initialPassword := row.c.DatabaseVersion, row.port, row.admin, row.c.GetInitialUser().GetUser(), row.initialPassword
	continuous := row.c.GetContinuousBackupConfig().GetEnabled()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		addr, pg, err := s.up(ctx, n, version, port, admin, initialUser, initialPassword, inst, source, continuous)
		if err != nil && ctx.Err() == nil {
			log.Printf("alloydb: %s: %v", n.String(), err)
		}
		if _, real := pg.(*pgServer); real && err == nil {
			rn.clientAddr, err = s.listenDatabase(ctx, n, inst.Name, inst.IpAddress, addr)
		}
		if err != nil {
			cancel()
		}
		rn.addr, rn.pg, rn.err = addr, pg, err
		if err == nil {
			s.mu.Lock()
			if cur, e := s.loadClusterLocked(n); e == nil {
				// The server keeps its port across restarts, and the
				// initial password isn't needed once the server has it.
				if _, p, e := net.SplitHostPort(addr); e == nil {
					cur.port, _ = strconv.Atoi(p)
				}
				cur.initialPassword = ""
				if db, e := s.db(n.Project); e == nil {
					s.saveClusterLocked(db, cur)
				}
			}
			s.mu.Unlock()
		}
		close(rn.ready)
		if done != nil {
			done(err)
		}
	}()
	return rn
}

// restoreFile is the SQL a cluster restored from a backup loads when its
// server is first created.
func (s *Service) restoreFile(n clusterName) string {
	return filepath.Join(s.clusterDir(n), "restore.dump")
}

// up pulls the image, starts the server and waits until it accepts logins.
func (s *Service) up(ctx context.Context, n clusterName, version alloydbpb.DatabaseVersion, port int, admin, initialUser, initialPassword string, inst *alloydbpb.Instance, source *replicaSource, continuous bool) (string, Postgres, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", nil, errors.New("no container runtime is set up")
	}
	image := imageFor(version)
	var pullLog bytes.Buffer
	if err := rt.Pull(ctx, image, &pullLog); err != nil {
		return "", nil, fmt.Errorf("the image %s couldn't be pulled: %v", image, err)
	}
	dir := s.clusterDir(n)
	data, init := filepath.Join(dir, "data"), filepath.Join(dir, "init")
	if err := os.MkdirAll(data, 0o755); err != nil {
		return "", nil, err
	}
	network := ""
	if rt, ok := rt.(postgres.NetworkRuntime); ok {
		network = s.networkName()
		if err := s.ensureNetwork(ctx, rt); err != nil {
			return "", nil, err
		}
	}
	if err := s.writeFlags(n, inst.GetDatabaseFlags()); err != nil {
		return "", nil, err
	}
	cpu := int64(inst.GetMachineConfig().GetCpuCount())
	mount := "/var/lib/postgresql/data"
	if version == alloydbpb.DatabaseVersion_POSTGRES_18 {
		mount = "/var/lib/postgresql"
	}
	c := containers.Container{
		Network: network, Args: postgres.ReplicationArgs("wal_keep_size=256MB"), CPUQuota: cpu * 100000, Memory: cpu * (8 << 30),
		Image: image, Name: s.containerName(n), Port: postgresPort,
		Labels: s.labels(), Mounts: map[string]string{data: mount, filepath.Join(dir, "settings"): "/alloydb-settings"},
		Env: map[string]string{
			"POSTGRES_USER": localAdmin, "POSTGRES_DB": "postgres", "POSTGRES_PASSWORD": admin,
			"PGDATA": mount + "/pgdata",
		},
	}
	_, real := rt.(postgres.StreamRuntime)
	c.KeepOnExit = real
	archive := real && inst.GetInstanceType() != alloydbpb.Instance_READ_POOL
	if archive {
		if err := s.configureArchive(n, &c, continuous); err != nil {
			return "", nil, err
		}
	}
	if source != nil {
		if source.run == nil {
			return "", nil, errors.New("the replica source is unavailable")
		}
		select {
		case <-source.run.ready:
			if source.run.err != nil {
				return "", nil, source.run.err
			}
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
		if pg, ok := source.run.pg.(*pgServer); ok {
			var required int
			if err := pg.db.QueryRowContext(ctx, "SELECT current_setting('max_connections')::int").Scan(&required); err != nil {
				return "", nil, err
			}
			configured, _ := strconv.Atoi(inst.GetDatabaseFlags()["max_connections"])
			if configured == 0 {
				configured = 100
			}
			if required > configured {
				c.Args = append(c.Args, "-c", "max_connections="+strconv.Itoa(required))
			}
		}
		if _, err := os.Stat(filepath.Join(data, "pgdata", "PG_VERSION")); errors.Is(err, os.ErrNotExist) {
			dsn := "host=" + s.containerName(source.name) + " user=" + localAdmin +
				" password=" + dbserver.QuoteConnValue(source.admin) + " sslmode=disable"
			seedCtx, cancel := context.WithTimeout(ctx, s.opts.StartTimeout)
			defer cancel()
			if err := postgres.Seed(seedCtx, rt, c, data, dsn); err != nil {
				return "", nil, err
			}
		}
	}
	// Existing data may have been initialized before replication was enabled.
	c.Command = []string{"sh", "-ec", `
if [ "${ALLOYDB_ARCHIVE:-}" = 1 ]; then
    chown postgres:postgres /alloydb-wal
fi
if [ -f "$PGDATA/pg_hba.conf.gcp-local-before-fence" ]; then
    cat "$PGDATA/pg_hba.conf.gcp-local-before-fence" > "$PGDATA/pg_hba.conf"
    rm "$PGDATA/pg_hba.conf.gcp-local-before-fence"
fi
if [ -s "$PGDATA/pg_hba.conf" ] && ! grep -q "^host replication all all scram-sha-256$" "$PGDATA/pg_hba.conf"; then
  echo "host replication all all scram-sha-256" >> "$PGDATA/pg_hba.conf"
fi
if [ -f "$PGDATA/postgresql.conf" ] && ! grep -Fq "'/alloydb-settings/flags.conf'" "$PGDATA/postgresql.conf"; then
    echo "include_if_exists = '/alloydb-settings/flags.conf'" >> "$PGDATA/postgresql.conf"
fi
exec docker-entrypoint.sh "$@"`, "sh"}
	if entries, _ := os.ReadDir(data); source == nil && len(entries) == 0 {
		// A new server runs the setup script once, then loads the backup it
		// was restored from.
		if err := os.MkdirAll(init, 0o700); err != nil {
			return "", nil, err
		}
		defer os.RemoveAll(init) // it holds passwords
		if err := os.WriteFile(filepath.Join(init, "00-gcp-local.sql"), []byte(initSQL(initialUser, initialPassword)), 0o600); err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(filepath.Join(init, "01-replication.sh"), []byte("#!/bin/sh\necho 'host replication all all scram-sha-256' >> \"$PGDATA/pg_hba.conf\"\n"), 0o755); err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(filepath.Join(init, "02-flags.sh"), []byte("#!/bin/sh\necho \"include_if_exists = '"+flagConfigPath+"'\" >> \"$PGDATA/postgresql.conf\"\n"), 0o755); err != nil {
			return "", nil, err
		}
		if dump, err := os.ReadFile(s.restoreFile(n)); err == nil {
			if err := os.WriteFile(filepath.Join(init, "restore.dump"), dump, 0o644); err != nil {
				return "", nil, err
			}
			script := restoreScript
			if _, err := os.Stat(filepath.Join(dir, "strict-restore")); err == nil {
				script = "#!/bin/sh\nexec psql -X -v ON_ERROR_STOP=1 --username \"$POSTGRES_USER\" --dbname template1 -f /docker-entrypoint-initdb.d/restore.dump\n"
			}
			if err := os.WriteFile(filepath.Join(init, "10-restore.sh"), []byte(script), 0o755); err != nil {
				return "", nil, err
			}
		}
		c.Mounts[init] = "/docker-entrypoint-initdb.d"
	}

	if port == 0 && source == nil {
		port = 5432 // a stack with one database is where clients expect it
	}
	if port != 0 {
		c.HostPort = strconv.Itoa(port)
	}
	addr, err := rt.Start(ctx, c)
	if err != nil && ctx.Err() == nil {
		c.HostPort = "" // the port is taken: any free one will do
		addr, err = rt.Start(ctx, c)
	}
	if err != nil {
		return "", nil, serverStartError(ctx, rt, c.Name, err)
	}
	deadline := time.NewTimer(s.opts.StartTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	attempts := 0
	for {
		pg, err := s.opts.Dial(ctx, addr, admin)
		if err == nil {
			if _, pending := os.Stat(filepath.Join(dir, "promote-pending")); pending == nil && source == nil {
				if pg, ok := pg.(*pgServer); ok {
					if err := promotePostgres(ctx, pg); err != nil {
						pg.Close()
						return "", nil, err
					}
				}
				os.Remove(filepath.Join(dir, "promote-pending"))
			}
			if _, staged := os.Stat(filepath.Join(dir, "recovery-pending")); staged == nil {
				if pg, ok := pg.(*pgServer); ok {
					if err := clearRecoverySettings(ctx, pg); err != nil {
						pg.Close()
						return "", nil, err
					}
				}
				os.Remove(filepath.Join(dir, "recovery-pending"))
			}
			if archive && source == nil && continuous {
				baseCtx, cancel := context.WithTimeout(ctx, s.opts.StartTimeout)
				err := s.ensureBaseBackup(baseCtx, n, c, admin)
				cancel()
				if err != nil {
					pg.Close()
					return "", nil, err
				}
			}
			os.Remove(s.restoreFile(n)) // loaded
			if source != nil {
				// Keep the previous primary's data until reverse replication starts.
				_ = dbserver.Remove(ctx, rt, c.Name+"-previous", filepath.Join(dir, "data.previous"), image)
			}
			return addr, pg, nil
		}
		attempts++
		if attempts%4 == 0 {
			if rt, ok := rt.(interface {
				ContainerRunning(context.Context, string) (bool, error)
			}); ok {
				if running, inspectErr := rt.ContainerRunning(ctx, c.Name); inspectErr == nil && !running {
					return "", nil, serverStartError(ctx, s.opts.Runtime, c.Name, err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-deadline.C:
			return "", nil, serverStartError(ctx, rt, c.Name, fmt.Errorf("the server didn't accept logins in %v: %w", s.opts.StartTimeout, err))
		case <-tick.C:
		}
	}
}

func serverStartError(ctx context.Context, runtime containers.Runtime, container string, err error) error {
	if rt, ok := runtime.(interface {
		ContainerLogs(context.Context, string) string
	}); ok {
		if log := rt.ContainerLogs(ctx, container); log != "" {
			return fmt.Errorf("the server couldn't start: %w: %s", err, log)
		}
	}
	return fmt.Errorf("the server couldn't start: %w", err)
}

// initSQL is what a new server runs once, as it is created: the role AlloyDB's
// users belong to, which owns the postgres database, and the cluster's initial
// user.
func initSQL(user, password string) string {
	if user == "" {
		user = initialUserDefault
	}
	// The postgres database belongs to the role, so its members can create
	// tables in the public schema, which PostgreSQL 15 shuts to everyone else.
	sql := "CREATE ROLE " + superRole + " NOLOGIN CREATEDB CREATEROLE;\nALTER DATABASE postgres OWNER TO " + superRole + ";\nCREATE ROLE " + quoteIdent(user) + " LOGIN CREATEDB CREATEROLE IN ROLE " + superRole
	if password != "" {
		sql += " PASSWORD " + quoteLiteral(password)
	}
	return sql + ";\n"
}

// restoreScript loads a backup's dump into a new server. The dump holds the
// roles the setup script created, so statements may fail, and the rest still
// has to run. The dump isn't named *.sql: the image would run that file
// itself, and stop at the first error.
const restoreScript = `#!/bin/sh
psql -v ON_ERROR_STOP=0 --username "$POSTGRES_USER" --dbname postgres -f /docker-entrypoint-initdb.d/restore.dump >/dev/null 2>&1
exit 0
`

// quoteIdent quotes a PostgreSQL identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// quoteLiteral quotes a PostgreSQL string, written so backslashes mean
// themselves whatever the server's settings.
func quoteLiteral(s string) string {
	s = strings.ReplaceAll(s, "'", "''")
	if strings.Contains(s, `\`) {
		return "E'" + strings.ReplaceAll(s, `\`, `\\`) + "'"
	}
	return "'" + s + "'"
}

// server returns a cluster's server, waiting for it to start.
func (s *Service) server(ctx context.Context, n clusterName) (Postgres, error) {
	s.mu.Lock()
	rn := s.runs[n.String()]
	s.mu.Unlock()
	if rn == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Cluster %s has no running primary instance, so it has no users yet. Create the primary instance first.", n.ID)
	}
	select {
	case <-rn.ready:
	case <-ctx.Done():
		return nil, status.Errorf(codes.Unavailable, "The server of cluster %s is still starting. Try again in a moment.", n.ID)
	}
	if rn.err != nil {
		return nil, status.Errorf(codes.Unavailable, "The server of cluster %s isn't running: %v", n.ID, rn.err)
	}
	return rn.pg, nil
}

// stopServer stops a cluster's server, keeping its data.
func (s *Service) stopServer(n clusterName) error {
	s.mu.Lock()
	rn := s.runs[n.String()]
	delete(s.runs, n.String())
	s.mu.Unlock()
	if rn != nil {
		rn.cancel()
		<-rn.ready
		if rn.pg != nil {
			rn.pg.Close()
		}
	}
	if s.opts.Runtime != nil {
		if err := s.opts.Runtime.Stop(context.Background(), s.containerName(n)); err != nil {
			return fmt.Errorf("stop the server: %w", err)
		}
	}
	return nil
}

// dump copies a cluster's data into a backup directory with pg_dumpall, run
// in a container of the cluster's own image against the cluster's server. The
// statements about gcp-local's admin account stay out, so a restore doesn't
// change the password its new server was created with.
func (s *Service) dump(ctx context.Context, n clusterName, backup backupName, image, addr, admin string) (int64, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, err
	}
	dir := s.backupDir(backup)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	script := `pg_dumpall -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" > /backup/raw.sql && ` +
		`sed -e '/^CREATE ROLE ` + localAdmin + `;/d' -e '/^ALTER ROLE ` + localAdmin + ` /d' /backup/raw.sql > /backup/dump.sql && rm /backup/raw.sql`
	var out bytes.Buffer
	code, err := s.opts.Runtime.Run(ctx, containers.Container{
		Image: image, Name: "gcp-local-alloydb-dump-" + s.stateKey + "-" + backup.Project + "-" + backup.Location + "-" + backup.ID,
		Labels:  s.labels(),
		Command: []string{"sh", "-c", script},
		Env:     map[string]string{"PGHOST": containers.HostName, "PGPORT": port, "PGUSER": localAdmin, "PGPASSWORD": admin},
		Mounts:  map[string]string{dir: "/backup"},
	}, &out)
	if err != nil {
		return 0, err
	}
	if code != 0 {
		return 0, fmt.Errorf("pg_dumpall exited with %d: %s", code, containers.LastLines(out.String(), 5))
	}
	info, err := os.Stat(filepath.Join(dir, "dump.sql"))
	if err != nil {
		return 0, fmt.Errorf("the dump wasn't written: %w", err)
	}
	return info.Size(), nil
}

// ---- Operations ----

func (s *Service) newOpLocked(db *sql.DB, n clusterName, target, verb string) (*longrunningpb.Operation, error) {
	md := &alloydbpb.OperationMetadata{CreateTime: timestamppb.New(s.opts.Now()), Target: target, Verb: verb, ApiVersion: "v1"}
	op := &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/operation-" + randomID(), Metadata: mustAny(md)}
	return op, s.SaveLocked(db, op)
}

// doneOpLocked records an operation that has already finished.
func (s *Service) doneOpLocked(db *sql.DB, n clusterName, target, verb string, res proto.Message) (*longrunningpb.Operation, error) {
	op, err := s.newOpLocked(db, n, target, verb)
	if err != nil {
		return nil, err
	}
	op.Metadata = mustAny(&alloydbpb.OperationMetadata{CreateTime: timestamppb.New(s.opts.Now()), EndTime: timestamppb.New(s.opts.Now()), Target: target, Verb: verb, ApiVersion: "v1"})
	return op, s.FinishLocked(db, op, res, nil)
}

// ---- Rendering ----

// renderInstanceLocked shows an instance: its stored state, unless the server
// that should be running isn't yet, and where clients connect.
func (s *Service) renderInstanceLocked(cn clusterName, row *clusterRow, inst *alloydbpb.Instance) *alloydbpb.Instance {
	out := cloneInstance(inst)
	out.Etag = ""
	out.Etag = etagOf(out)
	if out.State == alloydbpb.Instance_READY {
		key := cn.String()
		if out.InstanceType == alloydbpb.Instance_READ_POOL {
			key = out.Name
		}
		rn := s.runs[key]
		switch {
		case rn == nil || (!rn.isReady() && rn.failed() == nil):
			out.State = alloydbpb.Instance_MAINTENANCE
		case rn.failed() != nil:
			out.State = alloydbpb.Instance_FAILED
		}
	}
	if out.State == alloydbpb.Instance_READY || out.State == alloydbpb.Instance_CREATING {
		out.IpAddress, out.PublicIpAddress = address(row.port), address(row.port)
		if rn := s.runs[cn.String()]; rn.isReady() && rn.clientAddr != "" {
			out.IpAddress, out.PublicIpAddress = rn.clientAddr, rn.clientAddr
		}
		if out.InstanceType == alloydbpb.Instance_READ_POOL {
			if rn := s.runs[out.Name]; rn.isReady() {
				out.IpAddress, out.PublicIpAddress = rn.addr, rn.addr
			}
		}
		if out.State == alloydbpb.Instance_CREATING {
			out.IpAddress, out.PublicIpAddress = "", ""
		}
	}
	return out
}

// renderCluster shows a cluster without an etag: Terraform's provider takes it
// as a setting of its own, and a plan then wants to remove it.
func renderCluster(r *clusterRow) *alloydbpb.Cluster {
	out := cloneCluster(r.c)
	out.Etag = ""
	return out
}

func (s *Service) ensureNetwork(ctx context.Context, rt postgres.NetworkRuntime) error {
	s.networkMu.Lock()
	defer s.networkMu.Unlock()
	if s.networkReady {
		return nil
	}
	if err := rt.EnsureNetwork(ctx, s.networkName(), s.labels()); err != nil {
		return err
	}
	s.networkReady = true
	return nil
}

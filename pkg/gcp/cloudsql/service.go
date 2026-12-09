// Package cloudsql emulates Cloud SQL. The Cloud SQL Admin API (v1beta4)
// creates a real PostgreSQL or MySQL server in a Docker container for each
// instance, and databases and users inside it, over the server's own
// protocol. Clients connect straight to the server's port on 127.0.0.1.
//
// Data lives under the project's state directory and survives restarts:
// gcp-local starts each instance's server again when it starts.
package cloudsql

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "cloudsql"

// migrations is the Cloud SQL schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE sql_instances (
	name           TEXT PRIMARY KEY,
	spec           TEXT NOT NULL,
	port           INTEGER NOT NULL DEFAULT 0,
	admin_password TEXT NOT NULL
);
CREATE TABLE sql_operations (
	name    TEXT PRIMARY KEY,
	spec    TEXT NOT NULL,
	created INTEGER NOT NULL
);
`, certificateSchema, userSchema, rotationSchema, iamEmailSchema, operationsSchema, replacementSchema}

// KindSQL labels the containers of Cloud SQL instances.
const KindSQL = "sql"

// Options wires the service to the rest of gcp-local.
type Options struct {
	// ConnectorAddress overrides the address in connector metadata. It defaults
	// to loopback, including for connections using the PRIVATE address type.
	ConnectorAddress string

	Runtime               containers.Runtime
	Storage               ObjectStore
	AllowDeletedNameReuse bool
	Tokens                *iamcheck.Tokens
	Allowed               func(member, permission, resource string) bool
	PrivateRange          func(project, network, allocatedRange string) (netip.Prefix, error)
	// Dial connects to a server; nil opens a real connection.
	Dial Dial
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// StartTimeout is how long a new server may take to accept logins; zero
	// means three minutes.
	StartTimeout time.Duration
}

// Service is the Cloud SQL Admin API and the servers it runs.
type Service struct {
	opts     Options
	stateDir string
	stateKey string

	mu            sync.Mutex
	dbs           map[string]*sql.DB
	fallbackCA    *dbserver.CA
	fallbackPair  tls.Certificate
	fallbackNames string
	restarting    map[string]bool
	runs          map[string]*run // by "project/instance"

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// run is an instance's server, starting or running.
type run struct {
	cancel context.CancelFunc
	// ready closes once the server accepts logins or has failed to start;
	// addr and server, or err, are set before.
	ready                                      chan struct{}
	addr                                       string
	server                                     Server
	err                                        error
	ca                                         *dbserver.CA
	certificate                                tls.Certificate
	backendTLS                                 *tls.Config
	dns, connectionName, engine, adminPassword string
	dial, localDial                            func(context.Context) (net.Conn, error)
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

func (r *run) isReady() bool {
	select {
	case <-r.ready:
		return r.err == nil
	default:
		return false
	}
}

// Open opens the service and starts the servers of the instances it knows.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Tokens == nil {
		opts.Tokens = iamcheck.NewTokens(opts.Now, nil)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	if opts.StartTimeout == 0 {
		opts.StartTimeout = 3 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dbs: map[string]*sql.DB{}, restarting: map[string]bool{}, runs: map[string]*run{}, ctx: ctx, cancel: cancel,
	}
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
	type start struct {
		project  string
		instance *row
	}
	var starts []start
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			s.closeDBs()
			cancel()
			return nil, fmt.Errorf("load Cloud SQL state for %s: %w", p, err)
		}
		rows, err := s.instances(db)
		if err != nil {
			s.closeDBs()
			cancel()
			return nil, err
		}
		if err := s.recoverInterruptedOperations(db, p); err != nil {
			s.closeDBs()
			cancel()
			return nil, fmt.Errorf("recover Cloud SQL operations for %s: %w", p, err)
		}
		for _, r := range rows {
			if err := s.recoverReplacement(ctx, db, p, r); err != nil {
				s.closeDBs()
				cancel()
				return nil, fmt.Errorf("recover Cloud SQL data for %s: %w", key(p, r.name), err)
			}
			if path(r.spec, "settings", "ipConfiguration", "privateNetwork") != nil && str(r.spec, "gcpLocalPrivateIP") == "" && opts.PrivateRange != nil {
				if err := s.assignPrivateIP(p, r.spec, nil); err != nil {
					log.Printf("sql: %s: allocate private IP: %v", key(p, r.name), err)
				} else if err := s.saveLocked(db, r); err != nil {
					log.Printf("sql: %s: save private IP: %v", key(p, r.name), err)
				}
			}

			switch str(r.spec, "state") {
			case stateRunnable:
				starts = append(starts, start{project: p, instance: r})
			case statePending:
				// gcp-local stopped while the server was being created.
				r.spec["state"] = stateFailed
				s.saveLocked(db, r)
			}
		}
	}
	for _, entry := range starts {
		s.launch(entry.project, entry.instance, "", nil)
	}

	return s, nil
}

func (s *Service) labels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindSQL}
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

func (s *Service) closeDBs() {
	for _, db := range s.dbs {
		db.Close()
	}
	s.dbs = map[string]*sql.DB{}
}

// Close stops the servers.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.server != nil {
			r.server.Close()
		}
	}
	if s.opts.Runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.StopAll(ctx, s.labels())
		cancel()
	}
	if rt, ok := s.opts.Runtime.(sqlNetwork); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = rt.RemoveNetwork(ctx, s.networkName())
	}
	s.closeDBs()
	return nil
}

// ---- Stored state ----

// row is a stored instance.
type row struct {
	name          string
	spec          spec
	port          int
	adminPassword string
}

func (s *Service) instances(db *sql.DB) ([]*row, error) {
	rs, err := db.Query(`SELECT name, spec, port, admin_password FROM sql_instances ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []*row
	for rs.Next() {
		r := &row{}
		var raw string
		if err := rs.Scan(&r.name, &raw, &r.port, &r.adminPassword); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r.spec); err != nil {
			return nil, fmt.Errorf("read instance %s: %w", r.name, err)
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

func (s *Service) getLocked(project, name string) (*row, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := s.instances(db)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.name == name {
			return r, nil
		}
	}
	return nil, &userError{404, "instanceDoesNotExist", "The Cloud SQL instance does not exist."}
}

func (s *Service) saveLocked(db interface {
	Exec(string, ...any) (sql.Result, error)
}, r *row) error {
	raw, err := json.Marshal(r.spec)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO sql_instances (name, spec, port, admin_password) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET spec = excluded.spec, port = excluded.port, admin_password = excluded.admin_password`,
		r.name, string(raw), r.port, r.adminPassword)
	return err
}

func (s *Service) save(project string, r *row) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	return s.saveLocked(db, r)
}

// ---- Servers ----

func (s *Service) dataDir(project, name string) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "sql", name)
}

func key(project, name string) string { return project + "/" + name }

// launch starts an instance's server in the background and records it in
// s.runs. rootPassword is only used when the server is new. done, if set,
// is called once the server is up or has failed. Callers hold s.mu.
func (s *Service) launch(project string, r *row, rootPassword string, done func(error)) *run {
	ctx, cancel := context.WithCancel(s.ctx)
	run := &run{cancel: cancel, ready: make(chan struct{})}
	s.runs[key(project, r.name)] = run
	spec := clone(r.spec)
	name, port, admin := r.name, r.port, r.adminPassword
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		addr, server, err := s.up(ctx, project, name, spec, run, port, admin, rootPassword)
		if err != nil && ctx.Err() == nil {
			log.Printf("sql: %s: %v", key(project, name), err)
		}
		run.addr, run.server, run.err = addr, server, err
		if err == nil {
			// Another start of this server may keep another port.
			if _, p, e := net.SplitHostPort(addr); e == nil {
				if n, _ := strconv.Atoi(p); n != port {
					s.setPort(project, name, n)
				}
			}
		}
		close(run.ready)
		if done != nil {
			done(err)
		}
	}()
	return run
}

func (s *Service) setPort(project, name string, port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, err := s.getLocked(project, name); err == nil {
		r.port = port
		db, _ := s.db(project)
		s.saveLocked(db, r)
	}
}

// standardPort is the port a database usually listens on: a new server asks
// for it first, so a stack with one database is where clients expect it.
func standardPort(e engine) int {
	p, _ := strconv.Atoi(e.port)
	return p
}

// up pulls the image, starts the server and waits until it accepts logins.
func (s *Service) up(ctx context.Context, project, name string, sp spec, rn *run, port int, adminPassword, rootPassword string) (string, Server, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", nil, errors.New("no container runtime is set up")
	}
	version := str(sp, "databaseVersion")
	v := versions[version]
	region := str(sp, "region")
	dir := s.dataDir(project, name)
	if v.engine == sqlServerEngine {
		return s.upSQLServer(ctx, project, name, sp, rn, port, adminPassword, rootPassword)
	}
	c := dbserver.Container(v.engine.name, v.image, containerName(s.stateKey, project, name), dir, s.labels(), adminUser, adminPassword, "postgres")
	if version == "MYSQL_5_7" {
		if platformRuntime, ok := rt.(interface {
			PullPlatform(context.Context, string, string, *bytes.Buffer) error
		}); ok {
			c.Platform = "linux/amd64"
			if err := platformRuntime.PullPlatform(ctx, c.Image, c.Platform, new(bytes.Buffer)); err != nil {
				return "", nil, fmt.Errorf("MySQL 5.7 requires Docker linux/amd64 support: %w", err)
			}
		}
	}
	if v.engine.name == "mysql" {
		delete(c.Env, "MYSQL_ROOT_PASSWORD")
		c.Env["MYSQL_ALLOW_EMPTY_PASSWORD"] = "yes"
	}
	if cmd, env, ok := socketCommand(v.engine, connectionName(project, region, name)); ok {
		c.Command = cmd
		for k, v := range env {
			c.Env[k] = v
		}
		c.Mounts[containers.CloudSQLVolume(s.stateKey)] = socketDir
	} else {
		log.Printf("sql: %s: the instance's name is too long for a Unix socket, so Cloud Run can't reach it through /cloudsql", key(project, name))
	}
	if port == 0 {
		port = standardPort(v.engine)
	}
	c.HostPort = strconv.Itoa(port)
	c.Unpublished = privateOnly(sp)
	if c.Unpublished {
		c.HostPort = ""
		c.Network = "none"
	}
	replica := str(sp, "masterInstanceName") != ""
	participant := replica
	if c.Unpublished && !participant {
		s.mu.Lock()
		participant = len(s.replicaNamesLocked(project, name)) != 0
		s.mu.Unlock()
	}
	if !c.Unpublished || participant {
		if netRuntime, ok := rt.(sqlNetwork); ok {
			s.mu.Lock()
			err := netRuntime.EnsureNetwork(ctx, s.networkName(), s.labels())
			s.mu.Unlock()
			if err != nil {
				return "", nil, err
			}
			c.Network = s.networkName()
		}
	}
	if replica && v.engine == pgEngine {
		if err := rt.Pull(ctx, c.Image, new(bytes.Buffer)); err != nil {
			return "", nil, err
		}
		if err := s.seedPostgresReplica(ctx, c, dir, project, sp, adminPassword); err != nil {
			return "", nil, err
		}
	}
	s.mu.Lock()
	ca, err := s.caLocked(project, name)
	var crl []byte
	if err == nil {
		crl, err = s.certificateRevocationsLocked(project, name, ca)
	}
	s.mu.Unlock()
	if err != nil {
		return "", nil, err
	}
	if err := configureTLS(&c, dir, sp, rn, ca, crl); err != nil {
		return "", nil, err
	}
	args, _ := flagArguments(version, path(sp, "settings", "databaseFlags"))
	args = append(args, replicationArgs(c, version, replica && str(sp, "state") != statePending)...)
	c.Command[2] += " " + strings.Join(args, " ")
	rn.adminPassword = adminPassword
	rn.localDial = s.containerDial(c)
	var backendDial func(context.Context) (net.Conn, error)
	addr, server, err := dbserver.Start(ctx, rt, c, dir, initSQL(v.engine, adminPassword, rootPassword), s.opts.StartTimeout, func(ctx context.Context, addr string) (Server, error) {
		backendDial = s.backendDial(c, addr)
		if s.opts.Dial != nil {
			return s.opts.Dial(ctx, v.engine.name, addr, adminPassword)
		}
		server, err := dbserver.DialAdminWithTransport(ctx, v.engine.name, addr, adminUser, adminPassword, superRole, backendDial, rn.backendTLS)
		if err != nil {
			return nil, err
		}
		if mysql, ok := server.(interface {
			SetMySQLCertificatePolicy(context.Context, bool) error
		}); ok && !replica {
			if err := applyMySQLCertificatePolicy(ctx, mysql, dir, sslMode(sp) == "TRUSTED_CLIENT_CERTIFICATE_REQUIRED"); err != nil {
				server.Close()
				return nil, err
			}
		}
		return server, nil
	})
	rn.dial = backendDial
	if err == nil && c.Unpublished {
		s.setPort(project, name, 0)
	}
	return addr, server, err
}

// server returns an instance's server, waiting for it to start.
func (s *Service) server(ctx context.Context, project, name string) (Server, *row, error) {
	s.mu.Lock()
	r, err := s.getLocked(project, name)
	rn := s.runs[key(project, name)]
	s.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if st := str(r.spec, "state"); st != stateRunnable || rn == nil {
		if st == stateRunnable {
			st = stateRestarting
		}
		return nil, nil, &userError{409, "operationInProgress", "The instance isn't running (its state is " + st + "). Wait for its operation to finish."}
	}
	select {
	case <-rn.ready:
	case <-ctx.Done():
		return nil, nil, &userError{503, "backendError", "The instance's server is still starting."}
	case <-time.After(time.Minute):
		return nil, nil, &userError{503, "backendError", "The instance's server is still starting."}
	}
	if rn.err != nil {
		return nil, nil, &userError{503, "backendError", "The instance's server isn't running: " + rn.err.Error()}
	}
	return rn.server, r, nil
}

// ---- Operations ----

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// newOpLocked records an operation. status is "RUNNING" or "DONE".
func (s *Service) newOpLocked(project, kind, instance, status string) (spec, error) {
	now := s.opts.Now()
	op := spec{
		"kind": "sql#operation", "name": randomID(), "operationType": kind, "status": status,
		"targetId": instance, "targetProject": project,
		"insertTime": timestamp(now), "startTime": timestamp(now), "user": "",
	}
	if status == "DONE" {
		op["endTime"] = timestamp(now)
	}
	return op, s.saveOpLocked(project, op)
}

func (s *Service) saveOpLocked(project string, op spec) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(op)
	_, err = db.Exec(`INSERT INTO sql_operations (name, spec, created) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET spec = excluded.spec`, op["name"], string(raw), s.opts.Now().UnixNano())
	return err
}

// finishOp marks an operation done, with the error that stopped it.
func (s *Service) finishOp(project string, op spec, opErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op["status"], op["endTime"] = "DONE", timestamp(s.opts.Now())
	if opErr != nil {
		op["error"] = spec{"kind": "sql#operationErrors", "errors": []any{spec{"kind": "sql#operationError", "code": "INTERNAL_ERROR", "message": opErr.Error()}}}
	}
	s.saveOpLocked(project, op)
}

func (s *Service) getOp(project, name string) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	var raw string
	if err := db.QueryRow(`SELECT spec FROM sql_operations WHERE name = ?`, name).Scan(&raw); err != nil {
		return nil, &userError{404, "notFound", "The operation does not exist."}
	}
	var op spec
	return op, json.Unmarshal([]byte(raw), &op)
}

func (s *Service) listOps(project, instance string) ([]spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM sql_operations ORDER BY created DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spec
	for rows.Next() {
		var raw string
		var op spec
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &op) == nil && (instance == "" || op["targetId"] == instance) {
			out = append(out, op)
		}
	}
	return out, rows.Err()
}

// ---- Instances ----

// createInstance records a new instance and starts its server. The returned
// operation is done when the server accepts logins.
func (s *Service) createInstance(project string, req spec) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if primary := str(req, "masterInstanceName"); primary != "" && (str(req, "databaseVersion") == "" || str(req, "region") == "") {
		name := primary
		if _, n, ok := strings.Cut(primary, ":"); ok {
			name = n
		}
		if source, err := s.getLocked(project, name); err == nil {
			req = clone(req)
			req["databaseVersion"] = orDefault(str(req, "databaseVersion"), str(source.spec, "databaseVersion"))
			req["region"] = orDefault(str(req, "region"), str(source.spec, "region"))
		}
	}
	sp, root, err := newSpec(project, req, s.opts.Now())
	if err != nil {
		return nil, err
	}
	master, err := s.prepareReplicaLocked(project, sp)
	if err != nil {
		return nil, err
	}
	return s.createLocked(project, sp, root, "CREATE", nil, master)
}

func (s *Service) createLocked(project string, sp spec, root, kind string, source, master *row) (spec, error) {
	name := str(sp, "name")
	if versions[str(sp, "databaseVersion")].engine == sqlServerEngine {
		if _, ok := s.opts.Runtime.(sqlServerRuntime); !ok {
			return nil, &userError{501, "unimplemented", "SQL Server requires the Docker runtime and linux/amd64 support."}
		}
	}
	if s.ctx.Err() != nil {
		return nil, &userError{503, "backendError", "gcp-local is stopping."}
	}
	if _, err := s.getLocked(project, name); err == nil {
		return nil, &userError{409, "instanceAlreadyExists", "The Cloud SQL instance already exists."}
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if !s.opts.AllowDeletedNameReuse {
		var until int64
		err := db.QueryRow("SELECT reserved_until FROM sql_deleted_instances WHERE name=?", name).Scan(&until)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if until > s.opts.Now().Unix() {
			return nil, &userError{409, "instanceAlreadyExists", "This deleted instance name is reserved for one week."}
		}
	}
	if err := s.assignPrivateIP(project, sp, nil); err != nil {
		return nil, err
	}
	if s.restarting[key(project, name)] {
		return nil, &userError{409, "operationInProgress", "The previous instance is still being deleted."}
	}
	attachPrivatePrimary := master != nil && privateOnly(master.spec) && len(s.replicaNamesLocked(project, master.name)) == 0
	pw := make([]byte, 12)
	rand.Read(pw)
	r := &row{name: name, spec: sp, adminPassword: hex.EncodeToString(pw)}
	if master != nil {
		r.adminPassword = master.adminPassword
	}
	if source != nil {
		r.adminPassword = source.adminPassword
	}
	if err := s.saveLocked(db, r); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(project, kind, name, "RUNNING")
	if err != nil {
		return nil, err
	}
	opCopy := clone(op)
	if source != nil {
		s.restarting[key(project, source.name)] = true
	}
	if master != nil {
		s.restarting[key(project, master.name)] = true
	}
	complete := func(err error) {
		if err == nil && source != nil {
			var f *os.File
			f, err = os.CreateTemp(s.stateDir, "sql-clone-*.sql")
			if err == nil {
				f.Close()
				defer os.Remove(f.Name())
				err = s.dumpFile(s.ctx, project, source, f.Name(), false)
				if err == nil {
					err = s.loadFile(s.ctx, project, r, f.Name())
				}
			}
		}
		if err == nil && master != nil && versions[str(sp, "databaseVersion")].engine == mysqlEngine {
			err = s.seedMySQLReplica(s.ctx, project, master, r)
		}
		state := stateRunnable
		if err != nil {
			state = stateFailed
		}
		s.mu.Lock()
		if source != nil {
			delete(s.restarting, key(project, source.name))
		}
		if master != nil {
			delete(s.restarting, key(project, master.name))
		}
		if err == nil && source != nil {
			err = copyIAMUsers(db, orDefault(str(source.spec, "masterInstanceName"), source.name), name)
			if err != nil {
				state = stateFailed
			}
		}
		if cur, e := s.getLocked(project, name); e == nil {
			cur.spec["state"] = state
			s.saveLocked(db, cur)
		}
		s.mu.Unlock()
		s.finishOp(project, op, err)
	}
	if attachPrivatePrimary {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := s.stopInstance(s.ctx, project, master.name); err != nil {
				complete(err)
				return
			}
			if err := s.startReplacement(project, master); err != nil {
				complete(err)
				return
			}
			s.mu.Lock()
			s.launch(project, r, root, complete)
			s.mu.Unlock()
		}()
	} else {
		s.launch(project, r, root, complete)
	}

	return opCopy, nil
}

// updateInstance patches or replaces an instance's settings.
func (s *Service) updateInstance(project, name string, req spec, replace bool) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if st := str(r.spec, "state"); st != stateRunnable || s.restarting[key(project, name)] {
		return nil, &userError{409, "operationInProgress", "The instance can't be changed now (its state is " + st + ")."}
	}
	next, err := update(r.spec, req, replace)
	if err != nil {
		return nil, err
	}
	if err := s.assignPrivateIP(project, next, r.spec); err != nil {
		return nil, err
	}
	if str(next, "databaseVersion") != str(r.spec, "databaseVersion") {
		return s.upgradeLocked(project, r, next)
	}
	changed := !reflect.DeepEqual(path(r.spec, "settings", "databaseFlags"), path(next, "settings", "databaseFlags")) || sslMode(r.spec) != sslMode(next) || privateOnly(r.spec) != privateOnly(next)
	if changed {
		return s.applySettingsLocked(project, r, next, "UPDATE")
	}
	r.spec = next
	db, _ := s.db(project)
	if err := s.saveLocked(db, r); err != nil {
		return nil, err
	}
	return s.newOpLocked(project, "UPDATE", name, "DONE")
}

// restartInstance restarts an instance's server, keeping its data.
func (s *Service) restartInstance(project, name string) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if st := str(r.spec, "state"); st != stateRunnable || s.restarting[key(project, name)] {
		return nil, &userError{409, "operationInProgress", "The instance can't be restarted now (its state is " + st + ")."}
	}
	return s.restartLocked(project, name, "RESTART")
}

func (s *Service) restartLocked(project, name, kind string) (spec, error) {
	k := key(project, name)
	if s.ctx.Err() != nil || s.restarting[k] {
		return nil, &userError{409, "operationInProgress", "The instance is already restarting."}
	}
	op, err := s.newOpLocked(project, kind, name, "RUNNING")
	if err != nil {
		return nil, err
	}
	opCopy := clone(op)
	old := s.runs[k]
	delete(s.runs, k)
	s.restarting[k] = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		// The old server goes first: the new one takes its container name.
		if old != nil {
			old.cancel()
			<-old.ready
			if old.server != nil {
				old.server.Close()
			}
			if s.opts.Runtime != nil {
				s.opts.Runtime.Stop(s.ctx, containerName(s.stateKey, project, name))
			}
		}
		s.mu.Lock()
		cur, err := s.getLocked(project, name)
		if err != nil {
			s.mu.Unlock()
			s.finishOp(project, op, err)
			return
		}
		s.launch(project, cur, "", func(err error) {
			s.mu.Lock()
			delete(s.restarting, k)
			s.mu.Unlock()
			s.finishOp(project, op, err)
		})
		s.mu.Unlock()
	}()
	return opCopy, nil
}

// deleteInstance removes an instance, its server and its data.
func (s *Service) deleteInstance(project, name string) (spec, error) {
	s.mu.Lock()
	r, err := s.getLocked(project, name)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if s.ctx.Err() != nil || s.restarting[key(project, name)] || str(r.spec, "state") == statePending {
		s.mu.Unlock()
		return nil, &userError{409, "operationInProgress", "The instance is restarting."}
	}
	if protected, _ := path(r.spec, "settings", "deletionProtectionEnabled").(bool); protected {
		s.mu.Unlock()
		return nil, invalid("The instance can't be deleted: deletion protection is on. Turn it off, then delete the instance.")
	}
	if len(s.replicaNamesLocked(project, name)) != 0 {
		s.mu.Unlock()
		return nil, invalid("Delete or promote the read replicas before deleting the primary.")
	}
	k := key(project, name)
	rn := s.runs[k]
	delete(s.runs, k)
	s.restarting[k] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.restarting, k); s.mu.Unlock() }()

	if rn != nil {
		rn.cancel()
		<-rn.ready
		if rn.server != nil {
			rn.server.Close()
		}
	}
	dir := s.dataDir(project, name)
	image := versions[str(r.spec, "databaseVersion")].image
	if err := dbserver.Remove(context.Background(), s.opts.Runtime, containerName(s.stateKey, project, name), dir, image); err != nil {
		var cleanup *dbserver.CleanupError
		if !errors.As(err, &cleanup) {
			return nil, fmt.Errorf("stop the server: %w", err)
		}
		log.Printf("sql: %s: the data in %s wasn't removed: %v", key(project, name), dir, err)
	}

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
	for _, query := range []string{"DELETE FROM sql_client_certs WHERE instance=?", "DELETE FROM sql_pending_cas WHERE instance=?", "DELETE FROM sql_revoked_certs WHERE instance=?", "DELETE FROM sql_cas WHERE instance=?", "DELETE FROM sql_iam_users WHERE instance=?", "DELETE FROM sql_instances WHERE name=?"} {
		if _, err := tx.Exec(query, name); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec("INSERT INTO sql_deleted_instances(name,reserved_until) VALUES (?,?) ON CONFLICT(name) DO UPDATE SET reserved_until=excluded.reserved_until", name, s.opts.Now().AddDate(0, 0, 7).Unix()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.newOpLocked(project, "DELETE", name, "DONE")
}

// listInstances returns a project's instances as the API shows them.
func (s *Service) listInstances(project, base string) ([]spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := s.instances(db)
	if err != nil {
		return nil, err
	}
	var out []spec
	for _, r := range rows {
		out = append(out, s.renderLocked(project, r, base))
	}
	return out, nil
}

// renderLocked shows an instance: its stored state, unless the server
// that should be running isn't yet.
func (s *Service) renderLocked(project string, r *row, base string) spec {
	state := str(r.spec, "state")
	if rn := s.runs[key(project, r.name)]; state == stateRunnable && (rn == nil || !rn.isReady()) {
		state = stateRestarting
		if rn != nil && rn.failed() != nil {
			state = stateFailed
		}
	}
	sp := clone(r.spec)
	if names := s.replicaNamesLocked(project, r.name); len(names) > 0 {
		sp["replicaNames"] = names
	}
	return render(sp, state, base, r.port)
}

func (s *Service) getInstance(project, name, base string) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	return s.renderLocked(project, r, base), nil
}

// ---- Databases and users ----

// withServer runs fn against an instance's server and records the
// operation it is.
func (s *Service) withServer(ctx context.Context, project, instance, opType string, fn func(Server) error) (spec, error) {
	s.mu.Lock()
	if err := s.instanceAvailableLocked(project, instance); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	r, err := s.getLocked(project, instance)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if str(r.spec, "masterInstanceName") != "" {
		s.mu.Unlock()
		return nil, invalid("The instance is a read replica. Make changes on the primary.")
	}
	k := key(project, instance)
	s.restarting[k] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.restarting, k); s.mu.Unlock() }()
	server, _, err := s.server(ctx, project, instance)
	if err != nil {
		return nil, err
	}

	if err := fn(server); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newOpLocked(project, opType, instance, "DONE")
}

// ---- Console ----

// InstanceSummary is an instance as the console shows it.
type InstanceSummary struct {
	ID, Region, Version, State string
	// Address is where clients connect.
	Address string
	// Databases are the ones created in it, without the server's own.
	Databases []string
	Err       string
}

// systemDatabases exist in every new server.
var systemDatabases = map[string]bool{"postgres": true, "mysql": true, "sys": true, "information_schema": true, "performance_schema": true}

// Summaries lists a project's instances.
func (s *Service) Summaries(project string) []InstanceSummary {
	s.mu.Lock()
	db, err := s.db(project)
	var rows []*row
	if err == nil {
		rows, _ = s.instances(db)
	}
	type item struct {
		sum InstanceSummary
		run *run
	}
	var items []item
	for _, r := range rows {
		rn := s.runs[key(project, r.name)]
		sum := InstanceSummary{
			ID: r.name, Region: str(r.spec, "region"), Version: str(r.spec, "databaseVersion"),
			State: str(s.renderLocked(project, r, ""), "state"),
		}
		if r.port != 0 {
			sum.Address = net.JoinHostPort("127.0.0.1", strconv.Itoa(r.port))
		}
		items = append(items, item{sum, rn})
	}
	s.mu.Unlock()
	var out []InstanceSummary
	for _, it := range items {
		if it.run != nil && it.run.isReady() {
			ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
			dbs, err := it.run.server.Databases(ctx)
			cancel()
			if err != nil {
				it.sum.Err = "Couldn't list the databases: " + err.Error()
			}
			for _, d := range dbs {
				if !systemDatabases[d.Name] {
					it.sum.Databases = append(it.sum.Databases, d.Name)
				}
			}
			sort.Strings(it.sum.Databases)
		} else if it.run != nil && it.run.failed() != nil {
			it.sum.Err = it.run.failed().Error()
		}
		out = append(out, it.sum)
	}
	return out
}

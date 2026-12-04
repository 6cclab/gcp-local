// Package cloudsql emulates Cloud SQL. The Cloud SQL Admin API (v1beta4)
// creates a real PostgreSQL or MySQL server in a Docker container for each
// instance, and databases and users inside it, over the server's own
// protocol. Clients connect straight to the server's port on 127.0.0.1.
//
// Data lives under the project's state directory and survives restarts:
// local-stack starts each instance's server again when it starts.
package cloudsql

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"local-stack/pkg/containers"
	"local-stack/pkg/localstack"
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
`}

// KindSQL labels the containers of Cloud SQL instances.
const KindSQL = "sql"

// Options wires the service to the rest of local-stack.
type Options struct {
	Runtime containers.Runtime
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

	mu   sync.Mutex
	dbs  map[string]*sql.DB
	runs map[string]*run // by "project/instance"

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// run is an instance's server, starting or running.
type run struct {
	cancel context.CancelFunc
	// ready closes once the server accepts logins or has failed to start;
	// addr and server, or err, are set before.
	ready  chan struct{}
	addr   string
	server Server
	err    error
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
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Dial == nil {
		opts.Dial = dial
	}
	if opts.StartTimeout == 0 {
		opts.StartTimeout = 3 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: localstack.StateKey(stateDir),
		dbs: map[string]*sql.DB{}, runs: map[string]*run{}, ctx: ctx, cancel: cancel,
	}
	projects, err := localstack.ListProjects(stateDir)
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
		for _, r := range rows {
			switch str(r.spec, "state") {
			case stateRunnable:
				s.launch(p, r, "", nil)
			case statePending:
				// local-stack stopped while the server was being created.
				r.spec["state"] = stateFailed
				s.saveLocked(db, r)
			}
		}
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
	db, err := localstack.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := localstack.Migrate(db, migrationKey, migrations); err != nil {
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
	s.cancel()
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

func (s *Service) saveLocked(db *sql.DB, r *row) error {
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
	return filepath.Join(localstack.ProjectDir(s.stateDir, project), "sql", name)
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
		addr, server, err := s.up(ctx, project, name, str(spec, "region"), str(spec, "databaseVersion"), port, admin, rootPassword)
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
func (s *Service) up(ctx context.Context, project, name, region, version string, port int, adminPassword, rootPassword string) (string, Server, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", nil, errors.New("no container runtime is set up")
	}
	v := versions[version]
	var pullLog bytes.Buffer
	if err := rt.Pull(ctx, v.image, &pullLog); err != nil {
		return "", nil, fmt.Errorf("the image %s couldn't be pulled: %v", v.image, err)
	}
	dir := s.dataDir(project, name)
	data, init := filepath.Join(dir, "data"), filepath.Join(dir, "init")
	if err := os.MkdirAll(data, 0o755); err != nil {
		return "", nil, err
	}
	c := containers.Container{
		Image: v.image, Name: containerName(s.stateKey, project, name), Port: v.engine.port,
		Labels: s.labels(), Env: map[string]string{}, Mounts: map[string]string{},
	}
	switch v.engine.name {
	case "postgres":
		c.Env["POSTGRES_USER"], c.Env["POSTGRES_DB"], c.Env["POSTGRES_PASSWORD"] = adminUser, "postgres", adminPassword
		c.Env["PGDATA"] = "/var/lib/postgresql/data/pgdata"
		c.Mounts[data] = "/var/lib/postgresql/data"
	case "mysql":
		// root@% is the account Cloud SQL users know. The setup script
		// gives it its password.
		c.Env["MYSQL_ALLOW_EMPTY_PASSWORD"] = "yes"
		c.Mounts[data] = "/var/lib/mysql"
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
	if entries, _ := os.ReadDir(data); len(entries) == 0 {
		// A new server runs the setup script once.
		if err := os.MkdirAll(init, 0o700); err != nil {
			return "", nil, err
		}
		defer os.RemoveAll(init) // it holds passwords
		if err := os.WriteFile(filepath.Join(init, "00-local-stack.sql"), []byte(initSQL(v.engine, adminPassword, rootPassword)), 0o600); err != nil {
			return "", nil, err
		}
		c.Mounts[init] = "/docker-entrypoint-initdb.d"
	}

	if port == 0 {
		port = standardPort(v.engine)
	}
	c.HostPort = strconv.Itoa(port)
	addr, err := rt.Start(ctx, c)
	if err != nil && ctx.Err() == nil {
		c.HostPort = "" // the port is taken: any free one will do
		addr, err = rt.Start(ctx, c)
	}
	if err != nil {
		return "", nil, fmt.Errorf("the server couldn't start: %v", err)
	}
	deadline := time.NewTimer(s.opts.StartTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		server, err := s.opts.Dial(ctx, v.engine.name, addr, adminPassword)
		if err == nil {
			return addr, server, nil
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-deadline.C:
			rt.Stop(context.Background(), c.Name)
			return "", nil, fmt.Errorf("the server didn't accept logins in %v: %v", s.opts.StartTimeout, err)
		case <-tick.C:
		}
	}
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
	sp, root, err := newSpec(project, req, s.opts.Now())
	if err != nil {
		return nil, err
	}
	name := str(sp, "name")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, &userError{503, "backendError", "local-stack is stopping."}
	}
	if _, err := s.getLocked(project, name); err == nil {
		return nil, &userError{409, "instanceAlreadyExists", "The Cloud SQL instance already exists."}
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	pw := make([]byte, 12)
	rand.Read(pw)
	r := &row{name: name, spec: sp, adminPassword: hex.EncodeToString(pw)}
	if err := s.saveLocked(db, r); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(project, "CREATE", name, "RUNNING")
	if err != nil {
		return nil, err
	}
	opCopy := clone(op)
	s.launch(project, r, root, func(err error) {
		state := stateRunnable
		if err != nil {
			state = stateFailed
		}
		s.mu.Lock()
		if cur, e := s.getLocked(project, name); e == nil { // not deleted meanwhile
			cur.spec["state"] = state
			s.saveLocked(db, cur)
		}
		s.mu.Unlock()
		s.finishOp(project, op, err)
	})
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
	if st := str(r.spec, "state"); st != stateRunnable {
		return nil, &userError{409, "operationInProgress", "The instance can't be changed now (its state is " + st + ")."}
	}
	next, err := update(r.spec, req, replace)
	if err != nil {
		return nil, err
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
	if st := str(r.spec, "state"); st != stateRunnable {
		return nil, &userError{409, "operationInProgress", "The instance can't be restarted now (its state is " + st + ")."}
	}
	op, err := s.newOpLocked(project, "RESTART", name, "RUNNING")
	if err != nil {
		return nil, err
	}
	opCopy := clone(op)
	old := s.runs[key(project, name)]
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
			s.opts.Runtime.Stop(s.ctx, containerName(s.stateKey, project, name))
		}
		s.mu.Lock()
		cur, err := s.getLocked(project, name)
		if err != nil {
			s.mu.Unlock()
			s.finishOp(project, op, err)
			return
		}
		s.launch(project, cur, "", func(err error) { s.finishOp(project, op, err) })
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
	if protected, _ := path(r.spec, "settings", "deletionProtectionEnabled").(bool); protected {
		s.mu.Unlock()
		return nil, invalid("The instance can't be deleted: deletion protection is on. Turn it off, then delete the instance.")
	}
	rn := s.runs[key(project, name)]
	delete(s.runs, key(project, name))
	s.mu.Unlock()

	if rn != nil {
		rn.cancel()
		<-rn.ready
		if rn.server != nil {
			rn.server.Close()
		}
	}
	if s.opts.Runtime != nil {
		if err := s.opts.Runtime.Stop(context.Background(), containerName(s.stateKey, project, name)); err != nil {
			return nil, fmt.Errorf("stop the server: %w", err)
		}
	}
	if err := os.RemoveAll(s.dataDir(project, name)); err != nil {
		// On Linux Docker can leave files only root can remove.
		log.Printf("sql: %s: the data in %s wasn't removed: %v", key(project, name), s.dataDir(project, name), err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM sql_instances WHERE name = ?`, name); err != nil {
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
	return render(r.spec, state, base, r.port)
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

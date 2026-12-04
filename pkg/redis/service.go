// Package redis emulates Memorystore for Redis. Each instance is a real
// Redis server in a Docker container, reachable at the host and port the
// instance reports.
//
// Creating, upgrading and restarting an instance pull the image and start
// the container, so those run in the background while the operation
// Terraform polls stays open. Data is kept with an append-only file in the
// state directory, so it survives local-stack restarts: local-stack stops
// the containers when it stops and starts them again when it starts.
package redis

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/redis/apiv1/redispb"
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

	"local-stack/pkg/containers"
	"local-stack/pkg/localstack"
	"local-stack/pkg/lro"
	"local-stack/pkg/rest"
)

const migrationKey = "redis"

var migrations = []string{`
CREATE TABLE redis_instances (
	name        TEXT PRIMARY KEY,
	spec        TEXT NOT NULL,
	auth_string TEXT NOT NULL
);
` + lro.Schema("redis_operations")}

// KindRedis labels the Redis containers.
const KindRedis = "redis"

const (
	redisPort  = "6379"
	dataMount  = "/data" // where an instance's append-only file lives in its container
	stoppedMsg = "local-stack stopped before this finished. Try again."
)

// Options wires the service to the rest of local-stack.
type Options struct {
	Runtime containers.Runtime
	// Client talks to the servers; nil means the Redis protocol over TCP.
	Client Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// ReadyTimeout is how long a server may take to answer after it starts;
	// zero means 2 minutes. PollInterval is how often it's asked; zero
	// means 200ms.
	ReadyTimeout, PollInterval time.Duration
}

// Service is the Memorystore for Redis API and the servers behind it.
type Service struct {
	redispb.UnimplementedCloudRedisServer
	*lro.Store

	opts     Options
	stateDir string
	stateKey string

	mu  sync.Mutex
	dbs map[string]*sql.DB

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens the service. Instances that existed when local-stack stopped
// restart in the background (state REPAIRING until their server answers);
// ones that were still being created are removed.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Client == nil {
		opts.Client = RESP{}
	}
	if opts.ReadyTimeout == 0 {
		opts.ReadyTimeout = 2 * time.Minute
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = 200 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{opts: opts, stateDir: stateDir, stateKey: localstack.StateKey(stateDir), dbs: map[string]*sql.DB{}, ctx: ctx, cancel: cancel}
	s.Store = &lro.Store{Table: "redis_operations", Lock: &s.mu, DB: s.db}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	projects, err := localstack.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var restart []instanceName
	for _, p := range projects {
		names, err := s.recoverLocked(p)
		if err != nil {
			s.closeDBs()
			return nil, fmt.Errorf("load Memorystore state for %s: %w", p, err)
		}
		restart = append(restart, names...)
	}
	for _, n := range restart {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.restart(n)
		}()
	}
	return s, nil
}

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindRedis}
}

func (s *Service) containerName(n instanceName) string {
	return "local-stack-redis-" + s.stateKey + "-" + n.Project + "-" + n.Location + "-" + n.ID
}

// dataDir is where an instance's data lives, in the state directory.
func (s *Service) dataDir(n instanceName) string {
	return filepath.Join(localstack.ProjectDir(s.stateDir, n.Project), "redis", n.Location, n.ID)
}

// recoverLocked settles what a previous run left behind in a project and
// returns the instances to restart.
func (s *Service) recoverLocked(project string) ([]instanceName, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	open, err := s.UnfinishedLocked(db)
	if err != nil {
		return nil, err
	}
	for _, op := range open {
		s.FinishLocked(db, op, nil, status.New(codes.Aborted, stoppedMsg))
	}
	insts, _, err := s.listLocked(db, "")
	if err != nil {
		return nil, err
	}
	var restart []instanceName
	for _, inst := range insts {
		n, err := parseInstanceName(inst.Name)
		if err != nil {
			continue
		}
		switch inst.State {
		case redispb.Instance_CREATING, redispb.Instance_DELETING:
			// Never finished being created, or deleted halfway: finish removing it.
			if err := s.forgetLocked(db, n); err != nil {
				return nil, err
			}
		default:
			inst.State = redispb.Instance_REPAIRING
			inst.StatusMessage = "local-stack is restarting the server."
			_, auth, _ := s.loadLocked(n)
			if err := saveLocked(db, inst, auth); err != nil {
				return nil, err
			}
			restart = append(restart, n)
		}
	}
	return restart, nil
}

// Close stops the servers and closes the databases.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	s.snapshot()
	if s.opts.Runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.StopAll(ctx, s.containerLabels())
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeDBs()
}

// snapshot saves the data of the instances that persist, before their
// servers stop: Docker kills them, so Redis can't save on shutdown.
func (s *Service) snapshot() {
	type server struct{ addr, auth string }
	var servers []server
	s.mu.Lock()
	for _, db := range s.dbs {
		insts, auths, err := s.listLocked(db, "")
		if err != nil {
			continue
		}
		for i, inst := range insts {
			if persists(inst) && inst.State == redispb.Instance_READY && inst.Port != 0 {
				servers = append(servers, server{serverAddr(inst), auths[i]})
			}
		}
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, sv := range servers {
		s.opts.Client.Do(ctx, sv.addr, sv.auth, "SAVE")
	}
}

// serverAddr is where local-stack itself reaches an instance's server.
func serverAddr(inst *redispb.Instance) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(inst.Port)))
}

func (s *Service) closeDBs() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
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

// Handler serves the API (gRPC, and REST under /v1/).
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	redispb.RegisterCloudRedisServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{}
	if err := r.Register(redispb.File_google_cloud_redis_v1_cloud_redis_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	// Memorystore's service config routes operations under /v1/.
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

// ---- Storage ----

func saveLocked(db *sql.DB, inst *redispb.Instance, auth string) error {
	spec, err := protojson.Marshal(inst)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO redis_instances (name, spec, auth_string) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, auth_string = excluded.auth_string`, inst.Name, string(spec), auth)
	return err
}

// loadLocked reads an instance and its AUTH string.
func (s *Service) loadLocked(n instanceName) (*redispb.Instance, string, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, "", err
	}
	var spec, auth string
	err = db.QueryRow(`SELECT spec, auth_string FROM redis_instances WHERE name = ?`, n.String()).Scan(&spec, &auth)
	if err == sql.ErrNoRows {
		return nil, "", status.Errorf(codes.NotFound, "Instance %s doesn't exist.", n.ID)
	}
	if err != nil {
		return nil, "", err
	}
	inst := &redispb.Instance{}
	return inst, auth, protojson.Unmarshal([]byte(spec), inst)
}

// listLocked lists the instances whose names start with prefix, with their
// AUTH strings in the same order.
func (s *Service) listLocked(db *sql.DB, prefix string) ([]*redispb.Instance, []string, error) {
	rows, err := db.Query(`SELECT spec, auth_string FROM redis_instances WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []*redispb.Instance
	var auths []string
	for rows.Next() {
		var spec, auth string
		if err := rows.Scan(&spec, &auth); err != nil {
			return nil, nil, err
		}
		inst := &redispb.Instance{}
		if err := protojson.Unmarshal([]byte(spec), inst); err != nil {
			return nil, nil, err
		}
		out = append(out, inst)
		auths = append(auths, auth)
	}
	return out, auths, rows.Err()
}

// forgetLocked removes an instance's record and data.
func (s *Service) forgetLocked(db *sql.DB, n instanceName) error {
	if _, err := db.Exec(`DELETE FROM redis_instances WHERE name = ?`, n.String()); err != nil {
		return err
	}
	return os.RemoveAll(s.dataDir(n))
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func mustAny(m proto.Message) *anypb.Any {
	a, _ := anypb.New(m)
	return a
}

// ---- Servers ----

// launch starts the Redis server for an instance (replacing a running one),
// waits until it answers and applies the instance's settings. It returns
// the host address the server is reachable at.
func (s *Service) launch(ctx context.Context, n instanceName, inst *redispb.Instance, auth string) (string, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", errors.New("no container runtime is set up")
	}
	image := imageFor(inst.RedisVersion)
	var pullLog bytes.Buffer
	if err := rt.Pull(ctx, image, &pullLog); err != nil {
		return "", fmt.Errorf("the image %s couldn't be pulled: %v", image, err)
	}
	dir := s.dataDir(n)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Persistence is RDB snapshots or nothing, as in Memorystore: the save
	// setting comes with the instance's settings below. Protected mode is
	// off because Docker's port proxy connects from outside the container's
	// loopback.
	args := []string{"--appendonly", "no", "--protected-mode", "no"}
	if auth != "" {
		args = append(args, "--requirepass", auth)
	}
	// A server keeps its port across restarts and upgrades, so clients
	// configured with it keep working; a new one asks for Redis's own port.
	// When the port is taken, any free one will do.
	c := containers.Container{
		Image: image, Name: s.containerName(n), Port: redisPort, Args: args,
		HostPort: redisPort,
		Mounts:   map[string]string{dir: dataMount},
		User:     fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), // the data belongs to the user
		Labels:   s.containerLabels(),
	}
	if inst.Port != 0 {
		c.HostPort = strconv.Itoa(int(inst.Port))
	}
	addr, err := rt.Start(ctx, c)
	if err != nil && ctx.Err() == nil {
		c.HostPort = ""
		addr, err = rt.Start(ctx, c)
	}
	if err != nil {
		return "", fmt.Errorf("the server couldn't start: %v", err)
	}
	if err := s.waitReady(ctx, addr, auth); err != nil {
		return "", err
	}
	for _, cmd := range configCommands(nil, inst) {
		if _, err := s.opts.Client.Do(ctx, addr, auth, cmd...); err != nil {
			return "", fmt.Errorf("the server refused %s %s: %v", cmd[0]+" "+cmd[1], cmd[2], err)
		}
	}
	return addr, nil
}

func (s *Service) waitReady(ctx context.Context, addr, auth string) error {
	backstop := time.NewTimer(s.opts.ReadyTimeout)
	defer backstop.Stop()
	tick := time.NewTicker(s.opts.PollInterval)
	defer tick.Stop()
	for {
		if _, err := s.opts.Client.Do(ctx, addr, auth, "PING"); err == nil {
			return nil
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			return fmt.Errorf("the server didn't answer within %v", s.opts.ReadyTimeout)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// markReadyLocked records the address a server runs at and makes the
// instance READY. It returns false when the instance is gone or being
// deleted, in which case the caller removes the server.
func (s *Service) markReadyLocked(n instanceName, addr string, mutate func(*redispb.Instance)) (*redispb.Instance, bool) {
	inst, auth, err := s.loadLocked(n)
	if err != nil || inst.State == redispb.Instance_DELETING {
		return nil, false
	}
	_, port, _ := net.SplitHostPort(addr)
	p, _ := strconv.Atoi(port)
	if mutate != nil {
		mutate(inst)
	}
	inst.Host, inst.Port = containers.HostName, int32(p)
	inst.State, inst.StatusMessage = redispb.Instance_READY, ""
	if inst.ReadReplicasMode == redispb.Instance_READ_REPLICAS_ENABLED {
		// One server answers for the primary and the read endpoint.
		inst.ReadEndpoint, inst.ReadEndpointPort = inst.Host, inst.Port
	} else {
		inst.ReadEndpoint, inst.ReadEndpointPort = "", 0
	}
	db, _ := s.db(n.Project)
	if saveLocked(db, inst, auth) != nil {
		return nil, false
	}
	return inst, true
}

// discard stops an instance's server and removes its data.
func (s *Service) discard(n instanceName) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.opts.Runtime.Stop(ctx, s.containerName(n))
	os.RemoveAll(s.dataDir(n))
}

// restart starts the server of an instance that existed before local-stack
// started.
func (s *Service) restart(n instanceName) {
	s.mu.Lock()
	inst, auth, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		return
	}
	if !persists(inst) {
		// Without persistence, a restarted Memorystore server starts empty.
		os.RemoveAll(s.dataDir(n))
	}
	addr, err := s.launch(s.ctx, n, inst, auth)
	if s.ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if cur, auth, lerr := s.loadLocked(n); lerr == nil {
			cur.StatusMessage = "local-stack couldn't restart the server: " + err.Error()
			db, _ := s.db(n.Project)
			saveLocked(db, cur, auth)
		}
		return
	}
	if _, ok := s.markReadyLocked(n, addr, nil); !ok {
		s.mu.Unlock()
		s.discard(n)
		s.mu.Lock()
	}
}

// ---- Operations ----

func (s *Service) newOpLocked(db *sql.DB, n instanceName, verb string) (*longrunningpb.Operation, error) {
	md, _ := anypb.New(&redispb.OperationMetadata{CreateTime: timestamppb.New(s.opts.Now()), Target: n.String(), Verb: verb, ApiVersion: "v1"})
	op := &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/operation-" + randomID(), Metadata: md}
	return op, s.SaveLocked(db, op)
}

// doneOpLocked records an operation that has already finished.
func (s *Service) doneOpLocked(db *sql.DB, n instanceName, verb string, res proto.Message) (*longrunningpb.Operation, error) {
	op, err := s.newOpLocked(db, n, verb)
	if err != nil {
		return nil, err
	}
	md := &redispb.OperationMetadata{CreateTime: timestamppb.New(s.opts.Now()), EndTime: timestamppb.New(s.opts.Now()), Target: n.String(), Verb: verb, ApiVersion: "v1"}
	op.Metadata = mustAny(md)
	return op, s.FinishLocked(db, op, res, nil)
}

// failOpLocked finishes an operation with an error.
func (s *Service) failOpLocked(db *sql.DB, op *longrunningpb.Operation, code codes.Code, format string, args ...any) {
	s.FinishLocked(db, op, nil, status.Newf(code, format, args...))
}

func (s *Service) CreateInstance(_ context.Context, r *redispb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	if _, _, err := parseLocation(r.GetParent()); err != nil {
		return nil, err
	}
	n, err := parseInstanceName(r.GetParent() + "/instances/" + r.GetInstanceId())
	if err != nil {
		return nil, err
	}
	inst := proto.Clone(r.GetInstance()).(*redispb.Instance)
	if inst == nil {
		inst = &redispb.Instance{}
	}
	// What Memorystore decides is ignored in the request.
	inst.Name, inst.Host, inst.Port, inst.State, inst.StatusMessage = n.String(), "", 0, redispb.Instance_CREATING, ""
	inst.CurrentLocationId, inst.CreateTime, inst.Nodes, inst.PersistenceIamIdentity = "", nil, nil, ""
	inst.ReadEndpoint, inst.ReadEndpointPort, inst.ServerCaCerts, inst.MaintenanceSchedule = "", 0, nil, nil
	if err := prepare(n, inst, nil, s.opts.Now()); err != nil {
		return nil, err
	}
	auth := ""
	if inst.AuthEnabled {
		auth = uuid.NewString()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, _, err := s.loadLocked(n)
	if cur != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Instance %s already exists.", n.ID)
	}
	if status.Code(err) != codes.NotFound {
		return nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if err := saveLocked(db, inst, auth); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, "create")
	if err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.finishCreate(n, proto.Clone(op).(*longrunningpb.Operation)) // the goroutine finishes its own copy, not the one being served
	}()
	return op, nil
}

// finishCreate starts the new instance's server and finishes the
// operation.
func (s *Service) finishCreate(n instanceName, op *longrunningpb.Operation) {
	s.mu.Lock()
	inst, auth, err := s.loadLocked(n)
	s.mu.Unlock()
	if err != nil {
		return
	}
	addr, err := s.launch(s.ctx, n, inst, auth)
	if s.ctx.Err() != nil {
		return // local-stack is stopping; the next start removes the half-made instance
	}
	if err != nil {
		s.discard(n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _ := s.db(n.Project)
	if err != nil {
		db.Exec(`DELETE FROM redis_instances WHERE name = ?`, n.String())
		s.failOpLocked(db, op, codes.FailedPrecondition, "Instance %s couldn't be created: %v", n.ID, err)
		return
	}
	ready, ok := s.markReadyLocked(n, addr, nil)
	if !ok {
		s.mu.Unlock()
		s.discard(n)
		s.mu.Lock()
		s.failOpLocked(db, op, codes.Aborted, "Instance %s was deleted before it finished being created.", n.ID)
		return
	}
	s.FinishLocked(db, op, ready, nil)
}

func (s *Service) GetInstance(_ context.Context, r *redispb.GetInstanceRequest) (*redispb.Instance, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, _, err := s.loadLocked(n)
	return inst, err
}

func (s *Service) GetInstanceAuthString(_ context.Context, r *redispb.GetInstanceAuthStringRequest) (*redispb.InstanceAuthString, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if !inst.AuthEnabled {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s has no AUTH string: turn on auth_enabled to get one.", n.ID)
	}
	return &redispb.InstanceAuthString{AuthString: auth}, nil
}

// ListInstances lists a region's instances, or every region's with "-".
func (s *Service) ListInstances(_ context.Context, r *redispb.ListInstancesRequest) (*redispb.ListInstancesResponse, error) {
	project, location, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	prefix := "projects/" + project + "/locations/" + location + "/instances/"
	if location == "-" {
		prefix = "projects/" + project + "/locations/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	insts, _, err := s.listLocked(db, prefix)
	if err != nil {
		return nil, err
	}
	out := &redispb.ListInstancesResponse{}
	out.Instances = insts
	return out, nil
}

// UpdateInstance changes settings the running server takes without a
// restart: it applies them with CONFIG SET and finishes the operation.
func (s *Service) UpdateInstance(_ context.Context, r *redispb.UpdateInstanceRequest) (*longrunningpb.Operation, error) {
	in := r.GetInstance()
	n, err := parseInstanceName(in.GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The update_mask in the request is empty.")
	}
	if err := checkMask(paths); err != nil {
		return nil, err
	}
	s.mu.Lock()
	cur, auth, err := s.loadLocked(n)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if cur.State != redispb.Instance_READY {
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v: wait until it's READY to update it.", n.ID, cur.State)
	}
	upd := proto.Clone(cur).(*redispb.Instance)
	if err := rest.ApplyMask(upd, in, paths); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if upd.ReadReplicasMode != redispb.Instance_READ_REPLICAS_ENABLED && !hasPath(paths, "replica_count") && upd.Tier == redispb.Instance_STANDARD_HA {
		upd.ReplicaCount = 1 // turning read replicas off leaves the standard pair
	}
	if err := prepare(n, upd, cur, s.opts.Now()); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	newAuth := auth
	switch {
	case upd.AuthEnabled && auth == "":
		newAuth = uuid.NewString()
	case !upd.AuthEnabled:
		newAuth = ""
	}
	db, err := s.db(n.Project)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	busy := proto.Clone(cur).(*redispb.Instance)
	busy.State = redispb.Instance_UPDATING
	if err := saveLocked(db, busy, auth); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()

	cmds := configCommands(cur, upd)
	if newAuth != auth {
		cmds = append(cmds, []string{"CONFIG", "SET", "requirepass", newAuth}) // last: the commands before it use the old one
	}
	addr := serverAddr(cur)
	var applyErr error
	for _, cmd := range cmds {
		if _, applyErr = s.opts.Client.Do(s.ctx, addr, auth, cmd...); applyErr != nil {
			break
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if applyErr != nil {
		saveLocked(db, cur, auth) // back to READY, as it was
		return nil, status.Errorf(codes.Internal, "The server refused the update: %v", applyErr)
	}
	if upd.ReadReplicasMode == redispb.Instance_READ_REPLICAS_ENABLED {
		upd.ReadEndpoint, upd.ReadEndpointPort = upd.Host, upd.Port
	} else {
		upd.ReadEndpoint, upd.ReadEndpointPort = "", 0
	}
	if err := saveLocked(db, upd, newAuth); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, "update", upd)
}

func hasPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want || strings.HasPrefix(p, want+".") {
			return true
		}
	}
	return false
}

// UpgradeInstance restarts the server on a later Redis version, with the
// same data.
func (s *Service) UpgradeInstance(_ context.Context, r *redispb.UpgradeInstanceRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	target := r.GetRedisVersion()
	if versionIndex(target) < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "Unsupported redis_version %q. Memorystore offers %s.", target, versionNames())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if inst.State != redispb.Instance_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v: wait until it's READY to upgrade it.", n.ID, inst.State)
	}
	if versionIndex(target) <= versionIndex(inst.RedisVersion) {
		return nil, status.Errorf(codes.InvalidArgument, "Instance %s runs %s: you can only upgrade to a later version than that.", n.ID, inst.RedisVersion)
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	busy := proto.Clone(inst).(*redispb.Instance)
	busy.State = redispb.Instance_UPDATING
	if err := saveLocked(db, busy, auth); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, "upgrade")
	if err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.finishUpgrade(n, proto.Clone(op).(*longrunningpb.Operation), inst, auth, target)
	}()
	return op, nil
}

func (s *Service) finishUpgrade(n instanceName, op *longrunningpb.Operation, before *redispb.Instance, auth, target string) {
	upgraded := proto.Clone(before).(*redispb.Instance)
	upgraded.RedisVersion = target
	// An upgrade keeps the data, as Memorystore's does: the new server
	// loads a snapshot of the old one.
	if _, err := s.opts.Client.Do(s.ctx, serverAddr(before), auth, "SAVE"); err != nil && s.ctx.Err() == nil {
		s.mu.Lock()
		db, _ := s.db(n.Project)
		s.failOpLocked(db, op, codes.FailedPrecondition, "Instance %s couldn't be upgraded: its data couldn't be saved first: %v", n.ID, err)
		if cur, a, lerr := s.loadLocked(n); lerr == nil {
			cur.State = redispb.Instance_READY
			saveLocked(db, cur, a)
		}
		s.mu.Unlock()
		return
	}
	addr, err := s.launch(s.ctx, n, upgraded, auth)
	if s.ctx.Err() != nil {
		return
	}
	if err != nil {
		// The old server may be gone; bring it back on the old version.
		var back error
		addr, back = s.launch(s.ctx, n, before, auth)
		if s.ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		db, _ := s.db(n.Project)
		if back != nil {
			cur, a, _ := s.loadLocked(n)
			cur.State, cur.StatusMessage = redispb.Instance_REPAIRING, "local-stack couldn't restart the server: "+back.Error()
			saveLocked(db, cur, a)
		} else {
			s.markReadyLocked(n, addr, nil)
		}
		s.failOpLocked(db, op, codes.FailedPrecondition, "Instance %s couldn't be upgraded to %s: %v", n.ID, target, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _ := s.db(n.Project)
	ready, ok := s.markReadyLocked(n, addr, func(i *redispb.Instance) { i.RedisVersion = target })
	if !ok {
		s.mu.Unlock()
		s.discard(n)
		s.mu.Lock()
		s.failOpLocked(db, op, codes.Aborted, "Instance %s was deleted during the upgrade.", n.ID)
		return
	}
	s.FinishLocked(db, op, ready, nil)
}

// FailoverInstance swaps the primary and replica zones. There's no replica
// server: the one server keeps running with its data.
func (s *Service) FailoverInstance(_ context.Context, r *redispb.FailoverInstanceRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if inst.Tier != redispb.Instance_STANDARD_HA {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is on the BASIC tier: only STANDARD_HA instances have a replica to fail over to.", n.ID)
	}
	if inst.State != redispb.Instance_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v: wait until it's READY to fail it over.", n.ID, inst.State)
	}
	inst.CurrentLocationId, inst.AlternativeLocationId = inst.AlternativeLocationId, inst.CurrentLocationId
	inst.Nodes = nodesFor(inst)
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if err := saveLocked(db, inst, auth); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, "failover", inst)
}

func (s *Service) DeleteInstance(_ context.Context, r *redispb.DeleteInstanceRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	switch inst.State {
	case redispb.Instance_READY, redispb.Instance_REPAIRING:
	default:
		s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "Instance %s is %v: wait until it's READY to delete it.", n.ID, inst.State)
	}
	db, err := s.db(n.Project)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	inst.State = redispb.Instance_DELETING
	if err := saveLocked(db, inst, auth); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()

	s.discard(n)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := db.Exec(`DELETE FROM redis_instances WHERE name = ?`, n.String()); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, "delete", &emptypb.Empty{})
}

func (s *Service) ExportInstance(context.Context, *redispb.ExportInstanceRequest) (*longrunningpb.Operation, error) {
	return nil, status.Error(codes.Unimplemented, "Export isn't emulated: local-stack doesn't copy instance data to Cloud Storage. Data is kept in the state directory.")
}

func (s *Service) ImportInstance(context.Context, *redispb.ImportInstanceRequest) (*longrunningpb.Operation, error) {
	return nil, status.Error(codes.Unimplemented, "Import isn't emulated: local-stack doesn't read instance data from Cloud Storage. Load data over a connection to the instance.")
}

func (s *Service) RescheduleMaintenance(context.Context, *redispb.RescheduleMaintenanceRequest) (*longrunningpb.Operation, error) {
	return nil, status.Error(codes.Unimplemented, "Maintenance isn't emulated: local-stack never schedules maintenance.")
}

// ---- Dashboard ----

// InstanceSummary describes an instance for the dashboard.
type InstanceSummary struct {
	ID, Location, Version, Tier, Address, State, Message string
	MemoryGB                                             int32
}

// Summaries lists a project's instances.
func (s *Service) Summaries(project string) []InstanceSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil
	}
	insts, _, err := s.listLocked(db, "")
	if err != nil {
		return nil
	}
	var out []InstanceSummary
	for _, inst := range insts {
		n, err := parseInstanceName(inst.Name)
		if err != nil {
			continue
		}
		sum := InstanceSummary{ID: n.ID, Location: n.Location, Version: inst.RedisVersion, Tier: inst.Tier.String(),
			State: strings.ToLower(inst.State.String()), Message: inst.StatusMessage, MemoryGB: inst.MemorySizeGb}
		if inst.Host != "" {
			sum.Address = net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))
		}
		out = append(out, sum)
	}
	return out
}

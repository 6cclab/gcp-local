package redis

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	redisapi "cloud.google.com/go/redis/apiv1"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

const loc = "projects/my-project/locations/europe-west1"
const cacheName = loc + "/instances/cache"

// fakeClient stands in for the Redis protocol: it records the commands and
// answers "OK", or fails the ones fail picks.
type fakeClient struct {
	mu    sync.Mutex
	calls []call
	fail  func(args []string) error
}

type call struct {
	addr, auth string
	args       []string
}

func (f *fakeClient) Do(_ context.Context, addr, auth string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{addr, auth, args})
	if f.fail != nil {
		if err := f.fail(args); err != nil {
			return "", err
		}
	}
	return "OK", nil
}

// commands returns what was sent after the first n calls, as "AUTH CMD ARGS".
func (f *fakeClient) commands(skip int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls[skip:] {
		out = append(out, c.auth+" "+strings.Join(c.args, " "))
	}
	return out
}

func (f *fakeClient) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type env struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	rt     *containerstest.Runtime
	redis  *fakeClient
	svc    *Service
	srv    *httptest.Server
	client *redisapi.CloudRedisClient
}

var testClock = func() time.Time { return testNow }

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), rt: containerstest.New(), redis: &fakeClient{}}
	e.open()
	return e
}

// open starts the service on the state directory (again, after close).
func (e *env) open() {
	var err error
	if e.svc, err = Open(e.dir, Options{Runtime: e.rt, Client: e.redis, Now: testClock, ReadyTimeout: 30 * time.Second}); err != nil {
		e.t.Fatal(err)
	}
	h, err := e.svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	e.srv = httptest.NewUnstartedServer(h)
	e.srv.Config.Protocols = new(http.Protocols)
	e.srv.Config.Protocols.SetHTTP1(true)
	e.srv.Config.Protocols.SetUnencryptedHTTP2(true)
	e.srv.Start()
	if e.client, err = redisapi.NewCloudRedisRESTClient(e.ctx, option.WithEndpoint(e.srv.URL), option.WithoutAuthentication()); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(e.close)
}

// close stops the service; it's safe to call twice.
func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.client.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

// done waits for an operation to finish and returns it.
func (e *env) done(name string) *longrunningpb.Operation {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second) // backstop
	defer cancel()
	op, err := e.svc.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: name})
	if err != nil || !op.Done {
		e.t.Fatalf("operation %s: %v %v", name, op, err)
	}
	return op
}

// create makes an instance and waits for it.
func (e *env) create(id string, in *redispb.Instance) *redispb.Instance {
	e.t.Helper()
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: id, Instance: in})
	if err != nil {
		e.t.Fatal(err)
	}
	if res := e.done(op.Name()); res.GetError() != nil {
		e.t.Fatalf("create failed: %v", res.GetError())
	}
	return e.get(loc + "/instances/" + id)
}

func (e *env) get(name string) *redispb.Instance {
	e.t.Helper()
	inst, err := e.client.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return inst
}

// eventually waits for cond, which only background work makes true. The
// deadline is a backstop.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// codeOf is an error's gRPC code, also for the REST client's errors, which
// carry the status name (FAILED_PRECONDITION) in the body.
func codeOf(err error) codes.Code {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		var body struct{ Error struct{ Status string } }
		var c codes.Code
		if json.Unmarshal([]byte(ge.Body), &body) == nil && c.UnmarshalJSON([]byte(`"`+body.Error.Status+`"`)) == nil {
			return c
		}
	}
	return status.Code(err)
}

func wantCode(t *testing.T, err error, code codes.Code, contains string) {
	t.Helper()
	if codeOf(err) != code || !strings.Contains(err.Error(), contains) {
		t.Errorf("got %v, want %v mentioning %q", err, code, contains)
	}
}

func (e *env) started() []containers.Container {
	e.rt.Mu.Lock()
	defer e.rt.Mu.Unlock()
	return append([]containers.Container{}, e.rt.Started...)
}

func TestCreateStartsAServer(t *testing.T) {
	e := newEnv(t)
	inst := e.create("cache", &redispb.Instance{MemorySizeGb: 1, DisplayName: "Cache", Labels: map[string]string{"team": "web"},
		RedisConfigs: map[string]string{"maxmemory-policy": "allkeys-lru"}})

	started := e.started()
	if len(started) != 1 {
		t.Fatalf("started %d containers", len(started))
	}
	c := started[0]
	if c.Image != "redis:7.2" || c.Port != "6379" {
		t.Errorf("container: %+v", c)
	}
	if got := strings.Join(c.Args, " "); got != "--appendonly no --protected-mode no" {
		t.Errorf("server arguments: %s", got)
	}
	wantDir := filepath.Join(e.dir, "projects", "my-project", "redis", "europe-west1", "cache")
	if c.Mounts[wantDir] != "/data" {
		t.Errorf("data isn't kept in the state directory: %v", c.Mounts)
	}
	if st, err := os.Stat(wantDir); err != nil || !st.IsDir() {
		t.Errorf("data directory: %v", err)
	}
	if c.Labels[containers.LabelKind] != "redis" || c.Labels[containers.LabelState] == "" {
		t.Errorf("labels: %v", c.Labels)
	}

	// The instance reports where the server is.
	running := e.rt.Running()
	if len(running) != 1 || running[0] != c.Name {
		t.Errorf("running: %v", running)
	}
	// The name works on the host and in containers; gcp-local itself
	// talks to the server on loopback.
	_, port, _ := net.SplitHostPort(e.redis.calls[0].addr)
	if inst.Host != containers.HostName || inst.Port != mustInt(port) || e.redis.calls[0].addr != "127.0.0.1:"+port {
		t.Errorf("host %s port %d, server at %s", inst.Host, inst.Port, e.redis.calls[0].addr)
	}
	if inst.State != redispb.Instance_READY || inst.Name != cacheName || inst.DisplayName != "Cache" || inst.Labels["team"] != "web" {
		t.Errorf("instance: %v", inst)
	}
	if inst.ReadEndpoint != "" || inst.ReadEndpointPort != 0 {
		t.Errorf("read endpoint on an instance without read replicas: %s:%d", inst.ReadEndpoint, inst.ReadEndpointPort)
	}

	// The server was asked if it's up, then given its settings.
	want := []string{
		" PING",
		" CONFIG SET save ",
		" CONFIG SET maxmemory 1073741824",
		" CONFIG SET maxmemory-policy allkeys-lru",
	}
	if got := e.redis.commands(0); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s", strings.Join(got, "\n"))
	}
}

func mustInt(s string) int32 {
	n, _ := strconv.Atoi(s)
	return int32(n)
}

func TestCreateWithAuth(t *testing.T) {
	e := newEnv(t)
	inst := e.create("cache", &redispb.Instance{MemorySizeGb: 1, AuthEnabled: true, RedisVersion: "REDIS_6_X"})
	got, err := e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.AuthString) != 36 {
		t.Errorf("auth string %q", got.AuthString)
	}
	c := e.started()[0]
	if c.Image != "redis:6.2" {
		t.Errorf("image: %s", c.Image)
	}
	if args := strings.Join(c.Args, " "); !strings.HasSuffix(args, "--requirepass "+got.AuthString) {
		t.Errorf("the server doesn't require the AUTH string: %s", args)
	}
	for _, line := range e.redis.commands(0) {
		if !strings.HasPrefix(line, got.AuthString+" ") {
			t.Errorf("a command went without AUTH: %q", line)
		}
	}
	if !inst.AuthEnabled {
		t.Error("auth_enabled not kept")
	}

	e.create("open", &redispb.Instance{MemorySizeGb: 1})
	_, err = e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: loc + "/instances/open"})
	wantCode(t, err, codes.FailedPrecondition, "auth_enabled")
	if args := strings.Join(e.started()[1].Args, " "); strings.Contains(args, "requirepass") {
		t.Errorf("password on an instance without AUTH: %s", args)
	}
}

func TestCreateFillsWhatTerraformReadsBack(t *testing.T) {
	e := newEnv(t)
	inst := e.create("cache", &redispb.Instance{MemorySizeGb: 2, Tier: redispb.Instance_STANDARD_HA, ReadReplicasMode: redispb.Instance_READ_REPLICAS_ENABLED, LocationId: "europe-west1-c"})
	if inst.CurrentLocationId != "europe-west1-c" || inst.AlternativeLocationId != "europe-west1-b" || inst.ReplicaCount != 2 || len(inst.Nodes) != 3 {
		t.Errorf("locations and nodes: %v", inst)
	}
	if inst.PersistenceIamIdentity == "" || inst.ReservedIpRange == "" || inst.SecondaryIpRange == "" || inst.AuthorizedNetwork == "" || inst.CreateTime == nil {
		t.Errorf("output fields: %v", inst)
	}
	if inst.ReadEndpoint != inst.Host || inst.ReadEndpointPort == inst.Port || inst.ReadEndpointPort == 0 || inst.Port == 0 {
		t.Errorf("read endpoint %s:%d, primary %s:%d", inst.ReadEndpoint, inst.ReadEndpointPort, inst.Host, inst.Port)
	}
	if inst.PersistenceConfig.GetPersistenceMode() != redispb.PersistenceConfig_DISABLED || inst.TransitEncryptionMode != redispb.Instance_DISABLED {
		t.Errorf("persistence and TLS defaults: %v", inst)
	}
}

func TestCreateIgnoresOutputFields(t *testing.T) {
	e := newEnv(t)
	inst := e.create("cache", &redispb.Instance{MemorySizeGb: 1, Host: "8.8.8.8", Port: 1, State: redispb.Instance_REPAIRING, ReadEndpoint: "x", Name: "ignored",
		Nodes: []*redispb.NodeInfo{{Id: "mine"}}, StatusMessage: "hi"})
	if inst.Host != containers.HostName || inst.Port == 1 || inst.State != redispb.Instance_READY || inst.ReadEndpoint != "" || inst.Name != cacheName ||
		len(inst.Nodes) != 1 || inst.Nodes[0].Id != "node-0" || inst.StatusMessage != "" {
		t.Errorf("instance: %v", inst)
	}
}

func TestCreateRejects(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	for _, tt := range []struct {
		what, id string
		in       *redispb.Instance
		code     codes.Code
		msg      string
	}{
		{"exists", "cache", &redispb.Instance{MemorySizeGb: 1}, codes.AlreadyExists, "already exists"},
		{"no size", "other", &redispb.Instance{}, codes.InvalidArgument, "memory_size_gb"},
		{"bad id", "Other", &redispb.Instance{MemorySizeGb: 1}, codes.InvalidArgument, "Invalid instance ID"},
		{"TLS", "other", &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_5_0", TransitEncryptionMode: redispb.Instance_SERVER_AUTHENTICATION}, codes.InvalidArgument, "In-transit encryption"},
		{"bad config", "other", &redispb.Instance{MemorySizeGb: 1, RedisConfigs: map[string]string{"maxmemory-policy": "x"}}, codes.InvalidArgument, "maxmemory-policy"},
	} {
		_, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: tt.id, Instance: tt.in})
		if codeOf(err) != tt.code || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%s: got %v", tt.what, err)
		}
	}
	if n := len(e.started()); n != 1 {
		t.Errorf("a rejected create started %d containers", n)
	}
	list, _ := e.svc.ListInstances(e.ctx, &redispb.ListInstancesRequest{Parent: loc})
	if len(list.Instances) != 1 {
		t.Errorf("a rejected create left an instance: %v", list.Instances)
	}
}

func TestCreateStaysCreatingUntilTheServerIsUp(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	e.rt.Hold = map[string]chan struct{}{"redis:7.2": release}
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	got := e.get(cacheName)
	if got.State != redispb.Instance_CREATING || got.Host != "" || got.Port != 0 {
		t.Errorf("while the image is pulled: %v", got)
	}
	pending, err := e.svc.GetOperation(e.ctx, &longrunningpb.GetOperationRequest{Name: op.Name()})
	if err != nil || pending.Done {
		t.Errorf("operation while creating: %v %v", pending, err)
	}
	// Nothing changes an instance that's still being created.
	_, err = e.client.UpdateInstance(e.ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}, Instance: &redispb.Instance{Name: cacheName, DisplayName: "x"}})
	wantCode(t, err, codes.FailedPrecondition, "CREATING")
	_, err = e.client.DeleteInstance(e.ctx, &redispb.DeleteInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.FailedPrecondition, "CREATING")
	_, err = e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_7_2"})
	wantCode(t, err, codes.FailedPrecondition, "CREATING")

	close(release)
	if res := e.done(op.Name()); res.GetError() != nil {
		t.Fatal(res.GetError())
	}
	if got := e.get(cacheName); got.State != redispb.Instance_READY || got.Host == "" {
		t.Errorf("after: %v", got)
	}
}

func TestCreateFailsWhenTheImageCantBePulled(t *testing.T) {
	e := newEnv(t)
	e.rt.Missing = map[string]bool{"redis:7.2": true}
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	res := e.done(op.Name())
	if res.GetError() == nil || !strings.Contains(res.GetError().Message, "redis:7.2 couldn't be pulled") {
		t.Fatalf("operation: %v", res)
	}
	_, err = e.client.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.NotFound, "doesn't exist")
	if _, err := os.Stat(filepath.Join(e.dir, "projects", "my-project", "redis", "europe-west1", "cache")); !os.IsNotExist(err) {
		t.Errorf("data directory left: %v", err)
	}
	// The ID can be used again.
	e.rt.Missing = nil
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
}

func TestCreateFailsWhenTheServerRefusesASetting(t *testing.T) {
	e := newEnv(t)
	e.redis.fail = func(args []string) error {
		if len(args) > 2 && args[2] == "activedefrag" {
			return errtext("ERR Active defragmentation cannot be enabled")
		}
		return nil
	}
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1,
		RedisConfigs: map[string]string{"activedefrag": "yes"}}})
	if err != nil {
		t.Fatal(err)
	}
	res := e.done(op.Name())
	if res.GetError() == nil || !strings.Contains(res.GetError().Message, "Active defragmentation") {
		t.Fatalf("operation: %v", res)
	}
	if got := e.rt.Running(); len(got) != 0 {
		t.Errorf("server left running: %v", got)
	}
}

type errtext string

func (e errtext) Error() string { return string(e) }

func TestCreateFailsWhenTheServerNeverAnswers(t *testing.T) {
	e := newEnv(t)
	e.close()
	e.redis.fail = func(args []string) error { return errtext("connection refused") }
	var err error
	e.svc, err = Open(e.dir, Options{Runtime: e.rt, Client: e.redis, Now: testClock, ReadyTimeout: 50 * time.Millisecond, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e.t.Cleanup(func() { e.svc.Close() })
	h, _ := e.svc.Handler()
	srv := httptest.NewServer(h)
	defer srv.Close()
	e.client, _ = redisapi.NewCloudRedisRESTClient(e.ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if res := e.done(op.Name()); res.GetError() == nil || !strings.Contains(res.GetError().Message, "didn't answer") {
		t.Fatalf("operation: %v", res)
	}
}

func TestGetListAndNames(t *testing.T) {
	e := newEnv(t)
	e.create("a", &redispb.Instance{MemorySizeGb: 1})
	e.create("b", &redispb.Instance{MemorySizeGb: 1})
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: "projects/my-project/locations/us-central1", InstanceId: "c", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	e.done(op.Name())
	names := func(parent string) []string {
		var out []string
		it := e.client.ListInstances(e.ctx, &redispb.ListInstancesRequest{Parent: parent})
		for {
			inst, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.TrimPrefix(inst.Name, "projects/my-project/locations/"))
		}
	}
	if got := strings.Join(names(loc), " "); got != "europe-west1/instances/a europe-west1/instances/b" {
		t.Errorf("region: %s", got)
	}
	if got := strings.Join(names("projects/my-project/locations/-"), " "); got != "europe-west1/instances/a europe-west1/instances/b us-central1/instances/c" {
		t.Errorf("all regions: %s", got)
	}
	if got := names("projects/other-project/locations/-"); len(got) != 0 {
		t.Errorf("another project: %v", got)
	}
	_, err = e.client.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: loc + "/instances/zzz"})
	wantCode(t, err, codes.NotFound, "zzz")
	_, err = e.client.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: loc + "/instances/Bad"})
	wantCode(t, err, codes.InvalidArgument, "Invalid instance ID")
}

func update(e *env, paths []string, in *redispb.Instance) (*longrunningpb.Operation, error) {
	in.Name = cacheName
	op, err := e.client.UpdateInstance(e.ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}, Instance: in})
	if err != nil {
		return nil, err
	}
	return e.done(op.Name()), nil
}

func TestUpdateAppliesSettingsToTheRunningServer(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1, RedisConfigs: map[string]string{"maxmemory-policy": "allkeys-lru", "notify-keyspace-events": "KEA"}})
	before := e.redis.count()
	started := len(e.started())
	res, err := update(e, []string{"display_name", "labels", "memory_size_gb", "redis_configs"}, &redispb.Instance{
		DisplayName: "Bigger", Labels: map[string]string{"env": "dev"}, MemorySizeGb: 3, RedisConfigs: map[string]string{"maxmemory-policy": "noeviction"}})
	if err != nil || res.GetError() != nil {
		t.Fatal(err, res)
	}
	got := e.get(cacheName)
	if got.DisplayName != "Bigger" || got.Labels["env"] != "dev" || got.MemorySizeGb != 3 || got.RedisConfigs["maxmemory-policy"] != "noeviction" ||
		len(got.RedisConfigs) != 1 || got.State != redispb.Instance_READY {
		t.Errorf("instance: %v", got)
	}
	want := []string{
		" CONFIG SET maxmemory 3221225472",
		" CONFIG SET maxmemory-policy noeviction",
		" CONFIG SET notify-keyspace-events ",
	}
	if cmds := e.redis.commands(before); strings.Join(cmds, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s", strings.Join(cmds, "\n"))
	}
	if len(e.started()) != started {
		t.Error("an update restarted the server")
	}
	if got.Host == "" || got.Port == 0 || got.CreateTime == nil || len(got.Nodes) != 1 {
		t.Errorf("update lost fields it doesn't change: %v", got)
	}
	meta := &redispb.OperationMetadata{}
	if res.Metadata.UnmarshalTo(meta) != nil || meta.Verb != "update" || meta.Target != cacheName || meta.EndTime == nil {
		t.Errorf("metadata: %v", meta)
	}
}

func TestUpdateOnlyTouchesTheMask(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 2, DisplayName: "keep", Labels: map[string]string{"a": "b"}})
	if _, err := update(e, []string{"labels"}, &redispb.Instance{DisplayName: "dropped", MemorySizeGb: 9, Labels: map[string]string{"c": "d"}}); err != nil {
		t.Fatal(err)
	}
	got := e.get(cacheName)
	if got.DisplayName != "keep" || got.MemorySizeGb != 2 || len(got.Labels) != 1 || got.Labels["c"] != "d" {
		t.Errorf("instance: %v", got)
	}
}

func TestUpdateRejects(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 2})
	for _, tt := range []struct {
		what  string
		paths []string
		in    *redispb.Instance
		msg   string
	}{
		{"tier", []string{"tier"}, &redispb.Instance{Tier: redispb.Instance_STANDARD_HA}, "tier can't be updated"},
		{"version", []string{"redis_version"}, &redispb.Instance{RedisVersion: "REDIS_7_0"}, "redis_version"},
		{"no mask", nil, &redispb.Instance{}, "update_mask"},
		{"bad config", []string{"redis_configs"}, &redispb.Instance{RedisConfigs: map[string]string{"maxmemory-gb": "9"}}, "maxmemory-gb"},
		{"no size", []string{"memory_size_gb"}, &redispb.Instance{}, "memory_size_gb"},
		{"read replicas on basic", []string{"read_replicas_mode"}, &redispb.Instance{ReadReplicasMode: redispb.Instance_READ_REPLICAS_ENABLED}, "STANDARD_HA"},
	} {
		in := tt.in
		in.Name = cacheName
		_, err := e.client.UpdateInstance(e.ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: tt.paths}, Instance: in})
		if codeOf(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%s: got %v", tt.what, err)
		}
	}
	_, err := e.client.UpdateInstance(e.ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}, Instance: &redispb.Instance{Name: loc + "/instances/zzz"}})
	wantCode(t, err, codes.NotFound, "zzz")
}

func TestUpdateKeepsTheInstanceWhenTheServerRefuses(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1, DisplayName: "before"})
	e.redis.fail = func(args []string) error { return errtext("ERR no") }
	_, err := e.client.UpdateInstance(e.ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name", "memory_size_gb"}},
		Instance: &redispb.Instance{Name: cacheName, DisplayName: "after", MemorySizeGb: 2}})
	wantCode(t, err, codes.Internal, "refused")
	if got := e.get(cacheName); got.DisplayName != "before" || got.MemorySizeGb != 1 || got.State != redispb.Instance_READY {
		t.Errorf("instance after a failed update: %v", got)
	}
}

func TestUpdateAuth(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	before := e.redis.count()
	if _, err := update(e, []string{"auth_enabled"}, &redispb.Instance{AuthEnabled: true}); err != nil {
		t.Fatal(err)
	}
	pw, err := e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	if err != nil || pw.AuthString == "" {
		t.Fatal(pw, err)
	}
	cmds := e.redis.commands(before)
	if last := cmds[len(cmds)-1]; last != " CONFIG SET requirepass "+pw.AuthString {
		t.Errorf("last command: %q", last)
	}
	// With AUTH on, the next update logs in, and turning it off is the last command.
	before = e.redis.count()
	if _, err := update(e, []string{"auth_enabled"}, &redispb.Instance{}); err != nil {
		t.Fatal(err)
	}
	cmds = e.redis.commands(before)
	if last := cmds[len(cmds)-1]; last != pw.AuthString+" CONFIG SET requirepass " {
		t.Errorf("last command: %q", last)
	}
	for _, c := range cmds {
		if !strings.HasPrefix(c, pw.AuthString+" ") {
			t.Errorf("command without the current AUTH string: %q", c)
		}
	}
	_, err = e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	wantCode(t, err, codes.FailedPrecondition, "auth_enabled")
	// Keeping auth on keeps the same string.
	if _, err := update(e, []string{"auth_enabled"}, &redispb.Instance{AuthEnabled: true}); err != nil {
		t.Fatal(err)
	}
	pw2, _ := e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	if pw2.AuthString == "" || pw2.AuthString == pw.AuthString {
		t.Errorf("a re-enabled instance gets a new string, got %q after %q", pw2.AuthString, pw.AuthString)
	}
	before = e.redis.count()
	if _, err := update(e, []string{"labels"}, &redispb.Instance{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.redis.commands(before) {
		if strings.Contains(c, "requirepass") {
			t.Errorf("an update that doesn't touch AUTH reset it: %q", c)
		}
	}
}

func TestUpdateReadReplicas(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1, Tier: redispb.Instance_STANDARD_HA})
	if _, err := update(e, []string{"read_replicas_mode", "replica_count"}, &redispb.Instance{ReadReplicasMode: redispb.Instance_READ_REPLICAS_ENABLED, ReplicaCount: 3}); err != nil {
		t.Fatal(err)
	}
	got := e.get(cacheName)
	if got.ReplicaCount != 3 || len(got.Nodes) != 4 || got.ReadEndpoint != got.Host || got.ReadEndpointPort == got.Port || got.ReadEndpointPort == 0 || got.SecondaryIpRange == "" {
		t.Errorf("enabled: %v", got)
	}
	if _, err := update(e, []string{"read_replicas_mode"}, &redispb.Instance{}); err != nil {
		t.Fatal(err)
	}
	got = e.get(cacheName)
	if got.ReplicaCount != 1 || len(got.Nodes) != 2 || got.ReadEndpoint != "" || got.ReadEndpointPort != 0 || got.SecondaryIpRange != "" {
		t.Errorf("disabled: %v", got)
	}
}

func TestUpgrade(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_6_X", AuthEnabled: true})
	_, err := e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_6_X"})
	wantCode(t, err, codes.InvalidArgument, "later version")
	_, err = e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_5_0"})
	wantCode(t, err, codes.InvalidArgument, "later version")
	_, err = e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_9_0"})
	wantCode(t, err, codes.InvalidArgument, "REDIS_7_2")

	auth, _ := e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	calls := e.redis.count()
	op, err := e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_7_0"})
	if err != nil {
		t.Fatal(err)
	}
	if res := e.done(op.Name()); res.GetError() != nil {
		t.Fatal(res.GetError())
	}
	// The old server saves its data first, even without persistence, so the
	// new one loads it.
	if cmds := e.redis.commands(calls); len(cmds) == 0 || cmds[0] != auth.AuthString+" SAVE" {
		t.Errorf("commands after the upgrade started: %v", cmds)
	}
	got := e.get(cacheName)
	started := e.started()
	if got.RedisVersion != "REDIS_7_0" || got.State != redispb.Instance_READY || len(started) != 2 || started[1].Image != "redis:7.0" {
		t.Errorf("after: %v, started %v", got, started)
	}
	// The same container name and data directory: the new server finds the data and the password.
	if started[1].Name != started[0].Name || strings.Join(started[1].Args, " ") != strings.Join(started[0].Args, " ") {
		t.Errorf("upgrade changed the container's name or arguments:\n%+v\n%+v", started[0], started[1])
	}
	if len(e.rt.Running()) != 1 {
		t.Errorf("running: %v", e.rt.Running())
	}
}

func TestUpgradeRefusedWhenTheDataCantBeSaved(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_6_X"})
	e.redis.fail = func(args []string) error {
		if args[0] == "SAVE" {
			return errors.New("MISCONF disk full")
		}
		return nil
	}
	op, err := e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_7_2"})
	if err != nil {
		t.Fatal(err)
	}
	res := e.done(op.Name())
	if !strings.Contains(res.GetError().GetMessage(), "its data couldn't be saved first: MISCONF disk full") {
		t.Errorf("operation: %v", res)
	}
	if got := e.get(cacheName); got.RedisVersion != "REDIS_6_X" || got.State != redispb.Instance_READY || len(e.started()) != 1 {
		t.Errorf("after: %v, started %d", got, len(e.started()))
	}
}

// TestPersistence: an RDB instance keeps its data across a restart (saved
// when gcp-local stops, since Docker kills the server); one without
// persistence starts empty, as Memorystore's does.
// TestServerPorts: a new server asks for 6379, takes any free port when
// that's taken, and keeps its port when it restarts.
func TestServerPorts(t *testing.T) {
	e := newEnv(t)
	first := e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	e.rt.Mu.Lock()
	e.rt.StartErr = func(c containers.Container) error {
		if c.HostPort == "6379" {
			return errors.New("port is already allocated")
		}
		return nil
	}
	e.rt.Mu.Unlock()
	e.create("queue", &redispb.Instance{MemorySizeGb: 1})
	var asked []string
	for _, c := range e.started() {
		asked = append(asked, c.HostPort)
	}
	if strings.Join(asked, ",") != "6379,6379," {
		t.Errorf("host ports asked for: %q", asked)
	}
	e.rt.Mu.Lock()
	e.rt.StartErr = nil
	e.rt.Mu.Unlock()
	e.close()
	e.open()
	eventually(t, "the instance to be READY", func() bool { return e.get(cacheName).State == redispb.Instance_READY })
	var again string
	for _, c := range e.started() {
		if strings.HasSuffix(c.Name, "-cache") {
			again = c.HostPort
		}
	}
	if again != strconv.Itoa(int(first.Port)) {
		t.Errorf("restarted on port %q, want %d", again, first.Port)
	}
}

// With AnyPort, a new server leaves the host port to Docker.
func TestServerAnyPort(t *testing.T) {
	e := newEnv(t)
	e.svc.opts.AnyPort = true
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	for _, c := range e.started() {
		if c.HostPort != "" {
			t.Errorf("asked for host port %q", c.HostPort)
		}
	}
}

func TestPersistence(t *testing.T) {
	e := newEnv(t)
	kept := e.create("kept", &redispb.Instance{MemorySizeGb: 1, PersistenceConfig: rdb(redispb.PersistenceConfig_ONE_HOUR)})
	e.create("lost", &redispb.Instance{MemorySizeGb: 1})
	dir := func(id string) string {
		return filepath.Join(e.dir, "projects", "my-project", "redis", "europe-west1", id)
	}
	for _, id := range []string{"kept", "lost"} {
		if err := os.WriteFile(filepath.Join(dir(id), "dump.rdb"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	calls := e.redis.count()
	e.close()
	var saved []string
	for _, c := range e.redis.calls[calls:] {
		if c.args[0] == "SAVE" {
			saved = append(saved, c.addr)
		}
	}
	if want := "127.0.0.1:" + strconv.Itoa(int(kept.Port)); len(saved) != 1 || saved[0] != want {
		t.Errorf("saved %v, want only %s", saved, want)
	}

	e.open()
	eventually(t, "both instances to be READY", func() bool {
		return e.get(loc+"/instances/kept").State == redispb.Instance_READY && e.get(loc+"/instances/lost").State == redispb.Instance_READY
	})
	if _, err := os.Stat(filepath.Join(dir("kept"), "dump.rdb")); err != nil {
		t.Errorf("the RDB instance lost its snapshot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir("lost"), "dump.rdb")); !os.IsNotExist(err) {
		t.Errorf("the instance without persistence kept its data: %v", err)
	}
}

func TestUpgradeThatFailsKeepsTheOldVersion(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_6_X"})
	e.rt.Missing = map[string]bool{"redis:7.2": true}
	op, err := e.client.UpgradeInstance(e.ctx, &redispb.UpgradeInstanceRequest{Name: cacheName, RedisVersion: "REDIS_7_2"})
	if err != nil {
		t.Fatal(err)
	}
	res := e.done(op.Name())
	if res.GetError() == nil || !strings.Contains(res.GetError().Message, "redis:7.2 couldn't be pulled") {
		t.Fatalf("operation: %v", res)
	}
	got := e.get(cacheName)
	started := e.started()
	if got.RedisVersion != "REDIS_6_X" || got.State != redispb.Instance_READY || got.Host == "" || started[len(started)-1].Image != "redis:6.2" || len(e.rt.Running()) != 1 {
		t.Errorf("instance %v, started %v", got, started)
	}
}

func TestFailover(t *testing.T) {
	e := newEnv(t)
	e.create("basic", &redispb.Instance{MemorySizeGb: 1})
	_, err := e.client.FailoverInstance(e.ctx, &redispb.FailoverInstanceRequest{Name: loc + "/instances/basic"})
	wantCode(t, err, codes.FailedPrecondition, "STANDARD_HA")

	before := e.create("cache", &redispb.Instance{MemorySizeGb: 1, Tier: redispb.Instance_STANDARD_HA, LocationId: "europe-west1-b", AlternativeLocationId: "europe-west1-d"})
	op, err := e.client.FailoverInstance(e.ctx, &redispb.FailoverInstanceRequest{Name: cacheName, DataProtectionMode: redispb.FailoverInstanceRequest_FORCE_DATA_LOSS})
	if err != nil {
		t.Fatal(err)
	}
	if res := e.done(op.Name()); res.GetError() != nil {
		t.Fatal(res.GetError())
	}
	got := e.get(cacheName)
	if got.CurrentLocationId != "europe-west1-d" || got.AlternativeLocationId != "europe-west1-b" || got.LocationId != "europe-west1-b" ||
		got.Nodes[0].Zone != "europe-west1-d" || got.Nodes[1].Zone != "europe-west1-b" {
		t.Errorf("after failover: %v", got)
	}
	if got.Host != before.Host || got.Port != before.Port || len(e.started()) != 3 {
		t.Errorf("the server moved: %s:%d, started %d", got.Host, got.Port, len(e.started()))
	}
}

func TestDelete(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	e.create("keep", &redispb.Instance{MemorySizeGb: 1})
	dir := filepath.Join(e.dir, "projects", "my-project", "redis", "europe-west1", "cache")
	os.WriteFile(filepath.Join(dir, "appendonly.aof"), []byte("data"), 0o644)

	op, err := e.client.DeleteInstance(e.ctx, &redispb.DeleteInstanceRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	if res := e.done(op.Name()); res.GetError() != nil {
		t.Fatal(res.GetError())
	}
	_, err = e.client.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.NotFound, "cache")
	if running := e.rt.Running(); len(running) != 1 || !strings.HasSuffix(running[0], "-keep") {
		t.Errorf("running: %v", running)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("data left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "projects", "my-project", "redis", "europe-west1", "keep")); err != nil {
		t.Errorf("another instance's data: %v", err)
	}
	_, err = e.client.DeleteInstance(e.ctx, &redispb.DeleteInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.NotFound, "cache")
	// A new instance with the same ID starts empty.
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	if _, err := os.Stat(filepath.Join(dir, "appendonly.aof")); !os.IsNotExist(err) {
		t.Errorf("old data came back: %v", err)
	}
}

func TestTransferURIAndMaintenanceValidation(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	_, err := e.client.ExportInstance(e.ctx, &redispb.ExportInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.InvalidArgument, "Cloud Storage URI")
	_, err = e.client.ImportInstance(e.ctx, &redispb.ImportInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.InvalidArgument, "Cloud Storage URI")
	_, err = e.client.RescheduleMaintenance(e.ctx, &redispb.RescheduleMaintenanceRequest{Name: cacheName})
	wantCode(t, err, codes.InvalidArgument, "reschedule type")
}

// ---- Restarts ----

func TestInstancesRestartWhenGCPLocalStarts(t *testing.T) {
	e := newEnv(t)
	first := e.create("cache", &redispb.Instance{MemorySizeGb: 2, AuthEnabled: true, RedisConfigs: map[string]string{"maxmemory-policy": "noeviction"}})
	auth, _ := e.client.GetInstanceAuthString(e.ctx, &redispb.GetInstanceAuthStringRequest{Name: cacheName})
	e.create("basic", &redispb.Instance{MemorySizeGb: 1})
	e.close()
	if n := len(e.rt.Running()); n != 0 {
		t.Fatalf("closing left %d servers running", n)
	}

	release := make(chan struct{})
	e.rt.Hold = map[string]chan struct{}{"redis:7.2": release}
	calls := e.redis.count()
	e.open()
	got := e.get(cacheName)
	if got.State != redispb.Instance_REPAIRING || got.StatusMessage == "" {
		t.Errorf("while the server starts: %v", got)
	}
	sum := e.svc.Summaries("my-project")
	if len(sum) != 2 || sum[1].ID != "cache" || sum[1].State != "repairing" {
		t.Errorf("summaries: %+v", sum)
	}
	close(release)
	eventually(t, "both instances to be READY", func() bool {
		return e.get(cacheName).State == redispb.Instance_READY && e.get(loc+"/instances/basic").State == redispb.Instance_READY
	})
	got = e.get(cacheName)
	if got.StatusMessage != "" || got.Host != containers.HostName || got.Port == 0 || got.MemorySizeGb != 2 || got.CreateTime == nil || !got.CreateTime.AsTime().Equal(first.CreateTime.AsTime()) {
		t.Errorf("after: %v", got)
	}
	// The same server arguments, so the data and the AUTH string carry over; the settings are applied again.
	var restarted containers.Container
	for _, c := range e.started() {
		if strings.HasSuffix(c.Name, "-cache") {
			restarted = c
		}
	}
	if !strings.HasSuffix(strings.Join(restarted.Args, " "), "--requirepass "+auth.AuthString) {
		t.Errorf("restarted with %v", restarted.Args)
	}
	cmds := strings.Join(e.redis.commands(calls), "\n")
	if !strings.Contains(cmds, auth.AuthString+" CONFIG SET maxmemory-policy noeviction") || !strings.Contains(cmds, "CONFIG SET maxmemory 2147483648") {
		t.Errorf("settings not applied again:\n%s", cmds)
	}
	if got := e.rt.Running(); len(got) != 2 {
		t.Errorf("running: %v", got)
	}
}

func TestRestartThatFailsSaysWhyAndCanBeDeleted(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	e.close()
	e.rt.Missing = map[string]bool{"redis:7.2": true}
	e.open()
	eventually(t, "the failure to be recorded", func() bool { return strings.Contains(e.get(cacheName).StatusMessage, "couldn't restart") })
	got := e.get(cacheName)
	if got.State != redispb.Instance_REPAIRING || !strings.Contains(got.StatusMessage, "redis:7.2 couldn't be pulled") {
		t.Errorf("instance: %v", got)
	}
	_, err := e.client.UpdateInstance(e.ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}, Instance: &redispb.Instance{Name: cacheName}})
	wantCode(t, err, codes.FailedPrecondition, "REPAIRING")
	op, err := e.client.DeleteInstance(e.ctx, &redispb.DeleteInstanceRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	e.done(op.Name())
}

func TestDeleteWhileRestartingLeavesNothingRunning(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	e.close()
	release := make(chan struct{})
	e.rt.Hold = map[string]chan struct{}{"redis:7.2": release}
	e.open()
	op, err := e.client.DeleteInstance(e.ctx, &redispb.DeleteInstanceRequest{Name: cacheName})
	if err != nil {
		t.Fatal(err)
	}
	e.done(op.Name())
	close(release)
	// The restart finishes after the delete and must clean up after itself.
	e.svc.wg.Wait()
	if got := e.rt.Running(); len(got) != 0 {
		t.Errorf("running: %v", got)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "projects", "my-project", "redis", "europe-west1", "cache")); !os.IsNotExist(err) {
		t.Errorf("data left: %v", err)
	}
}

func TestInstanceStillBeingCreatedWhenGCPLocalStoppedIsRemoved(t *testing.T) {
	e := newEnv(t)
	e.rt.Hold = map[string]chan struct{}{"redis:7.2": make(chan struct{})} // never released
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	e.close()
	e.rt.Hold = nil
	e.open()
	_, err = e.client.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: cacheName})
	wantCode(t, err, codes.NotFound, "cache")
	res := e.done(op.Name())
	if res.GetError() == nil || res.GetError().Code != int32(codes.Aborted) || !strings.Contains(res.GetError().Message, "stopped") {
		t.Errorf("operation: %v", res)
	}
	if len(e.started()) != 0 {
		t.Errorf("a half-made instance was started: %v", e.started())
	}
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
}

func TestOpenRemovesLeftoverContainers(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 1})
	e.close()
	// A crash leaves containers behind: the fake's servers survive a missing Close.
	e.rt.Start(e.ctx, containers.Container{Name: "stray"})
	e.open()
	eventually(t, "the instance to restart", func() bool { return e.get(cacheName).State == redispb.Instance_READY })
	// StopAll in the fake removes everything, as Docker's removes the labelled ones.
	for _, name := range e.rt.Running() {
		if name == "stray" {
			t.Error("the leftover container wasn't removed")
		}
	}
}

// ---- Transport ----

func TestOperationsAreServedUnderV1(t *testing.T) {
	e := newEnv(t)
	op, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	e.done(op.Name())
	// Terraform polls the operation name under the endpoint's /v1/.
	res, err := http.Get(e.srv.URL + "/v1/" + op.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var got struct {
		Name     string
		Done     bool
		Response struct{ Name, Host, State string }
	}
	json.NewDecoder(res.Body).Decode(&got)
	if res.StatusCode != 200 || got.Name != op.Name() || !got.Done || got.Response.Name != cacheName || got.Response.State != "READY" || got.Response.Host != containers.HostName {
		t.Errorf("%d %+v", res.StatusCode, got)
	}
}

func TestRESTInstanceJSON(t *testing.T) {
	// What Terraform sends and reads, over plain REST.
	e := newEnv(t)
	body := `{"tier":"STANDARD_HA","memorySizeGb":1,"redisVersion":"REDIS_7_0","authEnabled":true,"redisConfigs":{"maxmemory-policy":"allkeys-lru"},"persistenceConfig":{"persistenceMode":"RDB","rdbSnapshotPeriod":"ONE_HOUR"}}`
	res, err := http.Post(e.srv.URL+"/v1/"+loc+"/instances?instanceId=cache", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var op struct{ Name string }
	json.NewDecoder(res.Body).Decode(&op)
	res.Body.Close()
	if res.StatusCode != 200 || op.Name == "" {
		t.Fatalf("create: %d", res.StatusCode)
	}
	e.done(op.Name)
	res, err = http.Get(e.srv.URL + "/v1/" + cacheName)
	if err != nil {
		t.Fatal(err)
	}
	var inst map[string]any
	json.NewDecoder(res.Body).Decode(&inst)
	res.Body.Close()
	pc, _ := inst["persistenceConfig"].(map[string]any)
	for k, want := range map[string]any{"state": "READY", "tier": "STANDARD_HA", "redisVersion": "REDIS_7_0", "host": containers.HostName, "connectMode": "DIRECT_PEERING",
		"transitEncryptionMode": "DISABLED", "currentLocationId": "europe-west1-a", "alternativeLocationId": "europe-west1-b", "authEnabled": true, "replicaCount": float64(1)} {
		if inst[k] != want {
			t.Errorf("%s: %v, want %v", k, inst[k], want)
		}
	}
	if pc["persistenceMode"] != "RDB" || pc["rdbSnapshotPeriod"] != "ONE_HOUR" || pc["rdbNextSnapshotTime"] == nil {
		t.Errorf("persistence: %v", pc)
	}
	if _, ok := inst["authString"]; ok {
		t.Error("the AUTH string is in the instance; it has its own endpoint")
	}
	res, err = http.Get(e.srv.URL + "/v1/" + cacheName + "/authString")
	if err != nil {
		t.Fatal(err)
	}
	var auth struct{ AuthString string }
	json.NewDecoder(res.Body).Decode(&auth)
	res.Body.Close()
	if len(auth.AuthString) != 36 {
		t.Errorf("auth string: %+v", auth)
	}
	// Terraform patches with a camelCase mask in the query.
	req, _ := http.NewRequest(http.MethodPatch, e.srv.URL+"/v1/"+cacheName+"?updateMask=displayName,memorySizeGb", strings.NewReader(`{"displayName":"Renamed","memorySizeGb":4}`))
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(res.Body).Decode(&op)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("patch: %d", res.StatusCode)
	}
	e.done(op.Name)
	if got := e.get(cacheName); got.DisplayName != "Renamed" || got.MemorySizeGb != 4 {
		t.Errorf("after patch: %v", got)
	}
}

func TestGRPC(t *testing.T) {
	e := newEnv(t)
	conn, err := grpc.NewClient(strings.TrimPrefix(e.srv.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := redispb.NewCloudRedisClient(conn)
	op, err := c.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "cache", Instance: &redispb.Instance{MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	e.done(op.Name)
	got, err := c.GetInstance(e.ctx, &redispb.GetInstanceRequest{Name: cacheName})
	if err != nil || got.State != redispb.Instance_READY {
		t.Fatal(got, err)
	}
	ops := longrunningpb.NewOperationsClient(conn)
	if done, err := ops.GetOperation(e.ctx, &longrunningpb.GetOperationRequest{Name: op.Name}); err != nil || !done.Done {
		t.Errorf("operation over gRPC: %v %v", done, err)
	}
}

func TestSummaries(t *testing.T) {
	e := newEnv(t)
	e.create("cache", &redispb.Instance{MemorySizeGb: 2, Tier: redispb.Instance_STANDARD_HA, RedisVersion: "REDIS_7_0"})
	e.create("a-small", &redispb.Instance{MemorySizeGb: 1})
	sum := e.svc.Summaries("my-project")
	if len(sum) != 2 || sum[0].ID != "a-small" || sum[1].ID != "cache" {
		t.Fatalf("summaries: %+v", sum)
	}
	inst := e.get(cacheName)
	want := InstanceSummary{ID: "cache", Location: "europe-west1", Version: "REDIS_7_0", Tier: "STANDARD_HA", State: "ready", MemoryGB: 2,
		Address: net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))}
	if sum[1] != want {
		t.Errorf("got %+v, want %+v", sum[1], want)
	}
	if got := e.svc.Summaries("other-project"); len(got) != 0 {
		t.Errorf("another project: %+v", got)
	}
}

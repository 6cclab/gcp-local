// Package gke serves the Kubernetes Engine API backed by local k3s clusters.
package gke

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const Version = "1.34.3"
const previousVersion = "1.34.2"

type Runtime interface {
	// Reconcile converges the runtime to the desired cluster, and reports
	// whether the API server and all desired nodes are ready.
	Reconcile(context.Context, string, *pb.Cluster, int32) (endpoint, ca string, ready bool, err error)
	Delete(context.Context, string, *pb.Cluster) error
	Close(context.Context) error
}

type Service struct {
	pb.UnimplementedClusterManagerServer
	dir      string
	runtime  Runtime
	now      func() time.Time
	maxNodes int32
	tick     sync.Mutex
	mu       sync.Mutex
	projects map[string]*projectState
}

type projectState struct {
	Serial     uint64
	Clusters   map[string]*clusterState
	Operations map[string]*pb.Operation
}

type clusterState struct {
	Spec                          *pb.Cluster
	Operation                     string
	Previous                      *pb.Cluster
	RemovingPool                  *pb.NodePool
	PreviousVersions              map[string]string
	PoolCounts                    map[string]int32
	IdleSince                     map[string]time.Time
	PendingSince                  time.Time
	Updates                       *pb.ClusterUpdate
	RotatingIP, RotateCredentials bool
}

func Open(dir string, runtime Runtime, maxNodes int32, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	if maxNodes <= 0 {
		maxNodes = 3
	}
	s := &Service{dir: dir, runtime: runtime, now: now, maxNodes: maxNodes, projects: map[string]*projectState{}}
	projects, err := gcplocal.ListProjects(dir)
	if err != nil {
		return nil, err
	}
	for _, project := range projects {
		data, err := os.ReadFile(s.path(project))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var state projectState
		if err := json.Unmarshal(data, &state); err != nil {
			return nil, fmt.Errorf("read GKE state for %s: %w", project, err)
		}
		for _, cluster := range state.Clusters {
			if cluster.Spec.Status == pb.Cluster_RUNNING {
				cluster.Spec.Status = pb.Cluster_PROVISIONING
			}
			cluster.PendingSince = now()
		}
		s.projects[project] = &state
	}
	return s, nil
}

func (s *Service) path(project string) string {
	return filepath.Join(gcplocal.ProjectDir(s.dir, project), "gke.json")
}

func (s *Service) save(project string, state *projectState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	path := s.path(project)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	s.projects[project] = state
	return nil
}

func (s *Service) copyProject(project string) *projectState {
	out := &projectState{Clusters: map[string]*clusterState{}, Operations: map[string]*pb.Operation{}}
	if p := s.projects[project]; p != nil {
		out.Serial = p.Serial
		for k, v := range p.Clusters {
			out.Clusters[k] = v
		}
		for k, v := range p.Operations {
			out.Operations[k] = v
		}
	}
	return out
}

func (s *Service) Close(ctx context.Context) error {
	s.tick.Lock()
	defer s.tick.Unlock()
	return s.runtime.Close(ctx)
}

func (s *Service) Handler() (http.Handler, error) {
	gr := grpc.NewServer()
	pb.RegisterClusterManagerServer(gr, s)
	r := &rest.Handler{}
	if err := r.Register(pb.File_google_container_v1_cluster_service_proto.Services().ByName("ClusterManager"), s); err != nil {
		return nil, err
	}
	return rest.Mux(gr, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if path, ok := strings.CutPrefix(req.URL.Path, "/v1beta1/"); ok {
			req = req.Clone(req.Context())
			req.URL.Path = "/v1/" + path
			req.URL.RawPath = ""
		}
		r.ServeHTTP(w, req)
	})), nil
}

const apiRoot = "https://container.googleapis.com/v1/"

func (s *Service) start(project string, p *projectState, key string, c *clusterState, kind pb.Operation_Type, target string, state pb.Cluster_Status) (*pb.Operation, error) {
	p.Serial++
	name := fmt.Sprintf("operation-%d", p.Serial)
	location := c.Spec.Location
	op := &pb.Operation{
		Name: name, Location: location, Zone: location, OperationType: kind, Status: pb.Operation_PENDING,
		SelfLink:   apiRoot + "projects/" + project + "/locations/" + location + "/operations/" + name,
		TargetLink: c.Spec.SelfLink + target, StartTime: timestamp(s.now()),
	}
	c.Spec.Status = state
	c.Operation, c.PendingSince = name, s.now()
	p.Clusters[key], p.Operations[name] = c, op
	if err := s.save(project, p); err != nil {
		return nil, status.Errorf(codes.Internal, "Save GKE state: %v", err)
	}
	return proto.CloneOf(op), nil
}

func timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

type task struct {
	project, key string
	cluster      *clusterState
}

// Tick advances pending operations. Runtime calls run outside the API lock so
// callers can observe progress while Docker is starting or stopping nodes.
func (s *Service) Tick(ctx context.Context) error {
	s.tick.Lock()
	defer s.tick.Unlock()
	s.mu.Lock()
	var tasks, running []task
	for project, p := range s.projects {
		for key, c := range p.Clusters {
			switch c.Spec.Status {
			case pb.Cluster_RUNNING:
				running = append(running, task{project, key, c})
			case pb.Cluster_PROVISIONING, pb.Cluster_RECONCILING, pb.Cluster_STOPPING:
				tasks = append(tasks, task{project, key, c})
			}
		}
	}
	s.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].project == tasks[j].project {
			return tasks[i].key < tasks[j].key
		}
		return tasks[i].project < tasks[j].project
	})
	var errs []error
	for _, t := range tasks {
		if ctx.Err() != nil {
			break
		}
		errs = append(errs, s.advance(ctx, t))
	}
	if reader, ok := s.runtime.(nodeActivityReader); ok {
		for _, t := range running {
			if ctx.Err() != nil {
				break
			}
			errs = append(errs, s.autoscale(ctx, t, reader))
		}
	}
	if runtime, ok := s.runtime.(interface {
		SyncLoadBalancers(context.Context, string, *pb.Cluster) error
	}); ok {
		for _, t := range running {
			if ctx.Err() != nil {
				break
			}
			errs = append(errs, runtime.SyncLoadBalancers(ctx, t.project, t.cluster.Spec))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) advance(ctx context.Context, t task) error {
	s.mu.Lock()
	p := s.copyProject(t.project)
	c := t.cluster
	if p.Clusters[t.key] != c {
		s.mu.Unlock()
		return nil
	}
	if op := p.Operations[c.Operation]; op != nil && op.Status == pb.Operation_PENDING {
		running := proto.CloneOf(op)
		running.Status = pb.Operation_RUNNING
		p.Operations[c.Operation] = running
		if err := s.save(t.project, p); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Unlock()

	spec := proto.CloneOf(c.Spec)
	deleting := spec.Status == pb.Cluster_STOPPING
	var endpoint, ca string
	var done bool
	var err error
	if deleting {
		err = s.runtime.Delete(ctx, t.project, spec)
		done = err == nil
	} else {
		endpoint, ca, done, err = s.runtime.Reconcile(ctx, t.project, runtimeCluster(c), s.maxNodes)
	}
	if ctx.Err() != nil {
		return nil
	}
	if err == nil && !done && s.now().Sub(c.PendingSince) >= 5*time.Minute {
		err = status.Error(codes.DeadlineExceeded, "Timed out waiting for the Kubernetes API and nodes to become ready.")
	}
	if err == nil && !done {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p = s.copyProject(t.project)
	if p.Clusters[t.key] != c {
		return nil
	}
	if op := p.Operations[c.Operation]; op != nil {
		op = proto.CloneOf(op)
		op.Status, op.EndTime = pb.Operation_DONE, timestamp(s.now())
		if err != nil {
			result := status.Convert(err)
			if result.Code() == codes.Unknown {
				result = status.New(codes.Internal, err.Error())
			}
			op.Error, op.StatusMessage = result.Proto(), err.Error()
		}
		p.Operations[op.Name] = op
	}
	if deleting && err == nil {
		delete(p.Clusters, t.key)
	} else {
		next := *c
		next.Spec, next.Operation, next.Previous, next.RemovingPool = spec, "", nil, nil
		if err != nil {
			spec.Status, spec.StatusMessage = pb.Cluster_ERROR, err.Error()
		} else {
			spec.Status, spec.StatusMessage = pb.Cluster_RUNNING, ""
			if c.Previous != nil {
				next.PreviousVersions = maps.Clone(c.PreviousVersions)
				if next.PreviousVersions == nil {
					next.PreviousVersions = map[string]string{}
				}
				if c.RemovingPool != nil {
					delete(next.PreviousVersions, c.RemovingPool.Name)
				}
				for _, pool := range spec.NodePools {
					if _, prior, err := poolAt(c.Previous, pool.Name); err == nil && prior.Version != pool.Version {
						if pool.Version == next.PreviousVersions[pool.Name] {
							delete(next.PreviousVersions, pool.Name)
						} else {
							next.PreviousVersions[pool.Name] = prior.Version
						}
					}
				}
			}
			spec.CurrentNodeVersion = spec.CurrentMasterVersion
			if len(spec.NodePools) > 0 {
				spec.CurrentNodeVersion = spec.NodePools[0].Version
			}
			spec.Endpoint, spec.MasterAuth.ClusterCaCertificate = endpoint, ca
			spec.CurrentNodeCount = 0
			for _, pool := range spec.NodePools {
				pool.Status = pb.NodePool_RUNNING
				pool.StatusMessage = capMessage(pool.InitialNodeCount, s.maxNodes)
				count := pool.InitialNodeCount
				if actual, ok := c.PoolCounts[pool.Name]; ok && pool.GetAutoscaling().GetEnabled() {
					count = actual
				}
				spec.CurrentNodeCount += min(count, s.maxNodes)
			}
		}
		p.Clusters[t.key] = &next
	}
	return s.save(t.project, p)
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

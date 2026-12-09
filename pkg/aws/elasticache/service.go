// Package elasticache serves the ElastiCache Query API and runs its cache nodes.
package elasticache

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
	"github.com/6cclab/stackyard/pkg/local"
)

const XMLNS = "http://elasticache.amazonaws.com/doc/2015-02-02/"

var migrations = []string{`CREATE TABLE elasticache_resources (
 region TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL,
 PRIMARY KEY (region,kind,id)
)`}

type fields map[string]any

func (f fields) str(key string) string { v, _ := f[key].(string); return v }
func (f fields) num(key string) int    { v, _ := f[key].(float64); return int(v) }
func (f fields) flag(key string) bool  { v, _ := f[key].(bool); return v }
func (f fields) list(key string) []string {
	switch v := f[key].(type) {
	case []string:
		return v
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (f fields) defaults(defaults fields) {
	for k, v := range defaults {
		if _, ok := f[k]; !ok {
			f[k] = v
		}
	}
}

type node struct {
	ID      string
	Port    int
	Shard   int
	Primary bool
}

type resource struct {
	Kind, ID, Region string
	Spec             fields
	Tags             map[string]string
	Parameters       map[string]string
	Nodes            []node
	Status, Job      string
	Due, Created     time.Time
}

type scope struct {
	account, region string
	db              *sql.DB
}

type Service struct {
	mu                 sync.Mutex
	stateDir, stateKey string
	dbs                *awslocal.DBs
	now                func() time.Time
	table              *protocol.Table
	server             cacheserver.Server
	client             cacheserver.Client
	recovering         bool
}

func Open(stateDir string, now func() time.Time, runtime containers.Runtime, client cacheserver.Client) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{recovering: true, stateDir: stateDir, stateKey: local.StateKey(stateDir), now: now,
		dbs: awslocal.NewDBs(stateDir, "elasticache", migrations), table: protocol.NewTable("elasticache"),
		server: cacheserver.Server{Runtime: runtime, Client: client}, client: client}
	if s.client == nil {
		s.client = cacheserver.RESP{}
	}
	s.register()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.QueryHandler(s.table, XMLNS) }

// Close saves Redis data and stops the containers. The next run reuses their
// data directories and tries to reclaim their published ports.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.server.Runtime == nil {
		return s.dbs.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	accounts, err := awslocal.ListAccounts(s.stateDir)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		resources, err := list(db, "", "")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, r := range resources {
			if !isCache(r.Kind) {
				continue
			}
			sc := scope{account, r.Region, db}
			for _, n := range r.Nodes {
				name := s.name(sc, r) + "-" + n.ID
				if _, err := s.server.Runtime.HostPort(ctx, name, internalPort(r, n)); err != nil {
					continue
				}
				if r.Spec.str("Engine") != "memcached" && n.Port != 0 {
					if _, err := s.command(ctx, n, r.password(), "SAVE"); err != nil {
						errs = append(errs, err)
					}
				}
				if err := s.server.Runtime.Stop(ctx, name); err != nil {
					errs = append(errs, err)
				}
			}
			if r.Kind == "replicationgroup" {
				if bridge, ok := s.server.Runtime.(networkRuntime); ok {
					if err := bridge.RemoveNetwork(ctx, s.name(sc, r)); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}
	}
	return errors.Join(append(errs, s.dbs.Close())...)
}

// register binds each model-derived request and response type to the service.
func register[I, O any](s *Service, action string) {
	protocol.Register(s.table, action, func(ctx context.Context, input *I) (*O, error) {
		var in fields
		if err := convert(input, &in); err != nil {
			return nil, err
		}
		caller := protocol.CallerFrom(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		db, err := s.dbs.For(caller.Account)
		if err != nil {
			return nil, err
		}
		result, err := s.call(ctx, scope{caller.Account, caller.Region, db}, action, in)
		if err != nil {
			return nil, err
		}
		out := new(O)
		return out, convert(result, out)
	})
}

func convert(src, dst any) error {
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func (sc scope) arn(kind, id string) string {
	return awslocal.MakeARN("elasticache", sc.region, sc.account, kind+":"+id)
}

func (s *Service) path(sc scope, r *resource) string {
	return filepath.Join(awslocal.AccountDir(s.stateDir, sc.account), "elasticache", sc.region, r.Kind, r.ID)
}

func (sc scope) save(r *resource) error {
	r.Region = sc.region
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = sc.db.Exec(`INSERT INTO elasticache_resources(region,kind,id,spec) VALUES(?,?,?,?)
  ON CONFLICT(region,kind,id) DO UPDATE SET spec=excluded.spec`, sc.region, r.Kind, r.ID, raw)
	return err
}

func (sc scope) load(kind, id string) (*resource, error) {
	var raw []byte
	err := sc.db.QueryRow(`SELECT spec FROM elasticache_resources WHERE region=? AND kind=? AND id=?`, sc.region, kind, strings.ToLower(id)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := new(resource)
	return r, json.Unmarshal(raw, r)
}

func (sc scope) remove(r *resource) error {
	_, err := sc.db.Exec(`DELETE FROM elasticache_resources WHERE region=? AND kind=? AND id=?`, sc.region, r.Kind, r.ID)
	return err
}

func list(db *sql.DB, region, kind string) ([]*resource, error) {
	rows, err := db.Query(`SELECT spec FROM elasticache_resources WHERE (?='' OR region=?) AND (?='' OR kind=?) ORDER BY region,kind,id`, region, region, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*resource
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		r := new(resource)
		if err := json.Unmarshal(raw, r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type kindInfo struct {
	singular, plural, id, status, missing, exists string
}

var kinds = map[string]kindInfo{
	"cluster":          {"CacheCluster", "CacheClusters", "CacheClusterId", "CacheClusterStatus", "CacheClusterNotFound", "CacheClusterAlreadyExists"},
	"replicationgroup": {"ReplicationGroup", "ReplicationGroups", "ReplicationGroupId", "Status", "ReplicationGroupNotFoundFault", "ReplicationGroupAlreadyExists"},
	"serverlesscache":  {"ServerlessCache", "ServerlessCaches", "ServerlessCacheName", "Status", "ServerlessCacheNotFoundFault", "ServerlessCacheAlreadyExistsFault"},
	"snapshot":         {"Snapshot", "Snapshots", "SnapshotName", "SnapshotStatus", "SnapshotNotFound", "SnapshotAlreadyExistsFault"},
	"user":             {"User", "Users", "UserId", "Status", "UserNotFound", "UserAlreadyExists"},
	"usergroup":        {"UserGroup", "UserGroups", "UserGroupId", "Status", "UserGroupNotFound", "UserGroupAlreadyExists"},
	"parametergroup":   {"CacheParameterGroup", "CacheParameterGroups", "CacheParameterGroupName", "", "CacheParameterGroupNotFound", "CacheParameterGroupAlreadyExists"},
	"subnetgroup":      {"CacheSubnetGroup", "CacheSubnetGroups", "CacheSubnetGroupName", "", "CacheSubnetGroupNotFoundFault", "CacheSubnetGroupAlreadyExists"},
	"securitygroup":    {"CacheSecurityGroup", "CacheSecurityGroups", "CacheSecurityGroupName", "", "CacheSecurityGroupNotFound", "CacheSecurityGroupAlreadyExists"},
}

func notFound(kind, id string) error {
	info := kinds[kind]
	status := http.StatusNotFound
	if kind == "subnetgroup" {
		status = http.StatusBadRequest
	}
	switch kind {
	case "cluster":
		return protocol.Errorf(status, info.missing, "CacheCluster not found: %s", id)
	case "parametergroup":
		return protocol.Errorf(status, info.missing, "CacheParameterGroup not found: %s", id)
	case "replicationgroup":
		return protocol.Errorf(status, info.missing, "The specified replication group does not exist.")
	}
	return protocol.Errorf(status, info.missing, "%s %s not found.", info.singular, id)
}

func (sc scope) require(kind, id string) (*resource, error) {
	r, err := sc.load(kind, id)
	if err == nil && r == nil {
		err = notFound(kind, id)
	}
	return r, err
}

func invalid(format string, args ...any) error {
	return protocol.Errorf(http.StatusBadRequest, "InvalidParameterValue", format, args...)
}

func invalidState(r *resource) error {
	code := "Invalid" + kinds[r.Kind].singular + "State"
	if r.Kind == "serverlesscache" {
		code += "Fault"
	}
	return protocol.Errorf(http.StatusBadRequest, code, "%s %s is not in the available state.", kinds[r.Kind].singular, r.ID)
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func (s *Service) create(sc scope, kind, id string, in fields) (*resource, error) {
	info := kinds[kind]
	limit := 50
	switch kind {
	case "replicationgroup":
		limit = 40
	case "parametergroup", "subnetgroup", "securitygroup":
		limit = 255
	}
	if len(id) > limit || !identifier.MatchString(id) || strings.HasSuffix(id, "-") || strings.Contains(id, "--") {
		return nil, invalid("Invalid %s: %s", info.id, id)
	}
	prior, err := sc.load(kind, id)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		if kind == "replicationgroup" {
			return nil, protocol.Errorf(http.StatusBadRequest, info.exists, "The specified replication group already exists.")
		}
		return nil, protocol.Errorf(http.StatusBadRequest, info.exists, "%s %s already exists.", info.singular, id)
	}
	spec := maps.Clone(in)
	tags := make(map[string]string)
	if err := mergeTags(tags, in["Tags"]); err != nil {
		return nil, err
	}
	delete(spec, "Tags")
	return &resource{Kind: kind, ID: id, Region: sc.region, Spec: spec, Tags: tags, Status: "available", Created: s.now()}, nil
}

func (s *Service) schedule(r *resource, status, job string) {
	r.Status, r.Job, r.Due = status, job, s.now().Add(time.Second)
}

// Tick advances jobs whose transition deadline has passed.
func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		log.Printf("elasticache: list accounts: %v", err)
		return
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			log.Printf("elasticache: open account %s: %v", account, err)
			continue
		}
		resources, err := list(db, "", "")
		if err != nil {
			log.Printf("elasticache: list account %s: %v", account, err)
			continue
		}
		for _, candidate := range resources {
			sc := scope{account, candidate.Region, db}
			if s.recovering && isCache(candidate.Kind) && candidate.Job != "delete" && s.server.Runtime != nil {
				if err := s.recoverCache(ctx, sc, candidate); err != nil {
					log.Printf("elasticache: recover %s: %v", candidate.ID, err)
				}
			}
			if candidate.Job == "" || s.now().Before(candidate.Due) || ctx.Err() != nil {
				continue
			}
			r, err := sc.load(candidate.Kind, candidate.ID)
			if err != nil || r == nil || r.Job == "" || s.now().Before(r.Due) || r.Spec.str("PendingSnapshot") != "" {
				continue
			}
			if err := s.finish(ctx, sc, r); err != nil {
				log.Printf("elasticache: %s %s %s: %v", r.Job, r.Kind, r.ID, err)
				if ctx.Err() == nil {
					if r.Job == "delete" {
						continue
					}
					if r.Job == "snapshot" && r.Spec.str("CopySource") == "" {
						if err := s.releaseSnapshotSource(sc, r); err != nil {
							log.Printf("elasticache: release snapshot source: %v", err)
						}
					}
					if r.Job == "create" && isCache(r.Kind) {
						if err := s.removeNodes(ctx, sc, r); err != nil {
							log.Printf("elasticache: clean up %s: %v", r.ID, err)
						}
					}
					r.Status, r.Job = "create-failed", ""
					if err := sc.save(r); err != nil {
						log.Printf("elasticache: save failed job for %s: %v", r.ID, err)
					}
				}
			}
		}
	}
	if ctx.Err() == nil {
		s.recovering = false
	}
}

func (s *Service) finish(ctx context.Context, sc scope, r *resource) error {
	switch r.Job {
	case "delete":
		if err := s.discard(ctx, sc, r); err != nil {
			return err
		}
		return sc.remove(r)
	case "failover":
		if err := s.failover(ctx, sc, r); err != nil {
			return err
		}
	case "create", "modify", "reboot", "recover":
		if isCache(r.Kind) {
			if err := s.reconcile(ctx, sc, r); err != nil {
				return err
			}
		}
	case "snapshot":
		if err := s.takeSnapshot(ctx, sc, r); err != nil {
			return err
		}
		if r.Spec.str("CopySource") == "" {
			if err := s.releaseSnapshotSource(sc, r); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown job %q", r.Job)
	}
	r.Status, r.Job = "available", ""
	if r.Kind == "user" || r.Kind == "usergroup" {
		r.Status = "active"
	}
	return sc.save(r)
}

func isCache(kind string) bool {
	return kind == "cluster" || kind == "replicationgroup" || kind == "serverlesscache"
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

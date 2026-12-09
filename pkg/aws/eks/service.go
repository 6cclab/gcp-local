// Package eks serves the EKS control plane and reconciles its k3s clusters.
package eks

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/k3s"
	"github.com/6cclab/stackyard/pkg/local"
)

const Version = "1.34"
const runtimeVersion = "1.34.3"
const issuerPrefix = "/_aws-local/eks/oidc/"
const webhookPrefix = "/_aws-local/eks/auth/"
const credentialsPrefix = "/_aws-local/eks/credentials/"

type Options struct {
	Runtime         containers.Runtime
	Endpoint        func() string
	VerifyToken     func(*http.Request) (protocol.Caller, error)
	RoleCredentials func(context.Context, string, string, string) (Document, error)
	Random          io.Reader
}

type Service struct {
	dbs           *awslocal.DBs
	now           func() time.Time
	dir, stateKey string
	opts          Options
	runtime       k3s.Runtime
	table         *protocol.Table
	mu            sync.Mutex
	pulled        map[string]bool
	bridge        *workloadBridge
}

type Document map[string]any

func (d Document) str(key string) string { value, _ := d[key].(string); return value }
func (d Document) obj(key string) Document {
	switch v := d[key].(type) {
	case Document:
		return v
	case map[string]any:
		return Document(v)
	default:
		return nil
	}
}
func (d Document) array(key string) []any { value, _ := d[key].([]any); return value }
func (d Document) integer(key string) int { value, _ := d[key].(float64); return int(value) }

func Open(dir string, now func() time.Time, opts Options) *Service {
	if now == nil {
		now = time.Now
	}
	if opts.Runtime == nil {
		opts.Runtime = &containers.Docker{}
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	if opts.Endpoint == nil {
		opts.Endpoint = func() string { return "" }
	}
	runtime, _ := opts.Runtime.(k3s.Runtime)
	s := &Service{dir: absoluteDir(dir), stateKey: local.StateKey(dir), now: now, opts: opts, runtime: runtime,
		dbs: awslocal.NewDBs(dir, "eks", []string{`CREATE TABLE eks_resources (
 region TEXT NOT NULL, cluster TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL,
 data TEXT NOT NULL, PRIMARY KEY(region,cluster,kind,name)
 );`}), table: protocol.NewTable("eks"), pulled: map[string]bool{}}
	s.register()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }

func (s *Service) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	accounts, err := awslocal.ListAccounts(s.dir)
	if err == nil {
		for _, account := range accounts {
			clusters, readErr := s.allClusters(ctx, account)
			err = errors.Join(err, readErr)
			if len(clusters) != 0 {
				err = errors.Join(err, s.opts.Runtime.StopAll(ctx, map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: "eks"}))
				break
			}
		}
	}
	if s.bridge != nil {
		err = errors.Join(err, s.bridge.https.Close(), s.bridge.http.Close())
	}
	return errors.Join(err, s.dbs.Close())
}

type scope struct {
	db              *sql.DB
	region, cluster string
}

func (s *Service) scope(account, region, cluster string) (scope, error) {
	db, err := s.dbs.For(account)
	return scope{db, region, cluster}, err
}

func (sc scope) get(ctx context.Context, kind, name string) (Document, error) {
	var raw []byte
	err := sc.db.QueryRowContext(ctx, `SELECT data FROM eks_resources WHERE region=? AND cluster=? AND kind=? AND name=?`, sc.region, sc.cluster, kind, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, protocol.Errorf(404, "ResourceNotFoundException", "No %s found for name: %s.", kind, name)
	}
	if err != nil {
		return nil, err
	}
	var d Document
	err = json.Unmarshal(raw, &d)
	return d, err
}

func (sc scope) save(ctx context.Context, kind, name string, d Document) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = sc.db.ExecContext(ctx, `INSERT INTO eks_resources VALUES(?,?,?,?,?) ON CONFLICT(region,cluster,kind,name) DO UPDATE SET data=excluded.data`, sc.region, sc.cluster, kind, name, raw)
	return err
}

func (sc scope) remove(ctx context.Context, kind, name string) error {
	_, err := sc.db.ExecContext(ctx, `DELETE FROM eks_resources WHERE region=? AND cluster=? AND kind=? AND name=?`, sc.region, sc.cluster, kind, name)
	return err
}

func (sc scope) list(ctx context.Context, kind string) ([]Document, error) {
	rows, err := sc.db.QueryContext(ctx, `SELECT data FROM eks_resources WHERE region=? AND cluster=? AND kind=? ORDER BY name`, sc.region, sc.cluster, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return documents(rows)
}

func documents(rows *sql.Rows) ([]Document, error) {
	out := []Document{}
	for rows.Next() {
		var raw []byte
		var d Document
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Service) allClusters(ctx context.Context, account string) ([]Document, error) {
	db, err := s.dbs.For(account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT data FROM eks_resources WHERE kind='cluster'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return documents(rows)
}

func (s *Service) stamp() float64 { return float64(s.now().UnixMilli()) / 1000 }

var resourceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

func invalid(format string, args ...any) error {
	return protocol.Errorf(400, "InvalidParameterException", format, args...)
}
func conflict(format string, args ...any) error {
	return protocol.Errorf(409, "ResourceInUseException", format, args...)
}

func public(d Document) Document {
	out := maps.Clone(d)
	for k := range out {
		if strings.HasPrefix(k, "_") {
			delete(out, k)
		}
	}
	return out
}

func (s *Service) id() (string, error) {
	var value [16]byte
	if _, err := io.ReadFull(s.opts.Random, value[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[:4], value[4:6], value[6:8], value[8:10], value[10:]), nil
}
func (s *Service) clusterDir(c Document) string { return filepath.Join(s.dir, "eks", c.str("_id")) }

func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts, err := awslocal.ListAccounts(s.dir)
	if err != nil {
		log.Printf("eks: list accounts: %v", err)
		return
	}
	for _, account := range accounts {
		clusters, err := s.allClusters(ctx, account)
		if err != nil {
			log.Printf("eks: list clusters: %v", err)
			continue
		}
		for _, c := range clusters {
			if err := s.reconcile(ctx, account, c); err != nil && ctx.Err() == nil {
				log.Printf("eks: reconcile %s: %v", c.str("arn"), err)
			}
		}
	}
}

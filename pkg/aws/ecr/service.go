// Package ecr serves the private ECR API and Docker registry.
package ecr

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local"
	"github.com/6cclab/stackyard/pkg/registry"
)

const TargetPrefix = "AmazonEC2ContainerRegistry_V20150921"

var migrations = []string{registry.Schema + `
CREATE TABLE ecr_objects (
 region TEXT NOT NULL,
 kind TEXT NOT NULL,
 name TEXT NOT NULL,
 value BLOB NOT NULL,
 PRIMARY KEY (region, kind, name)
);
`}

type Service struct {
	mu       sync.Mutex
	dbs      map[string]*sql.DB
	dir      string
	now      func() time.Time
	table    *protocol.Table
	endpoint func() string

	authorizeReplication ReplicationAuthorizer
	replicationErrors    map[string]string
	secrets              SecretReader
}

func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dir: stateDir, now: now, dbs: map[string]*sql.DB{}, table: protocol.NewTable("ecr")}
	s.registerRepositories()
	s.registerImages()
	s.registerLayers()
	s.registerLifecycle()
	s.registerSettings()
	return s
}

func (s *Service) SetEndpoint(endpoint func() string) { s.endpoint = endpoint }
func (s *Service) Table() *protocol.Table             { return s.table }

type hostKey struct{}

func (s *Service) Handler() http.Handler {
	api := protocol.JSONHandlerWithBodyLimit(s.table, TargetPrefix, "1.1", 28<<20)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), hostKey{}, r.Host)))
	})
}

func (s *Service) host(ctx context.Context) string {
	if s.endpoint != nil {
		if endpoint, err := url.Parse(s.endpoint()); err == nil && endpoint.Port() != "" {
			return net.JoinHostPort("localhost", endpoint.Port())
		}
	}
	if host, _ := ctx.Value(hostKey{}).(string); host != "" {
		if _, port, err := net.SplitHostPort(host); err == nil {
			return net.JoinHostPort("localhost", port)
		}
	}
	return fmt.Sprintf("localhost:%d", awslocal.DefaultPort)
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	clear(s.dbs)
	return errors.Join(errs...)
}

func (s *Service) db(account string) (*sql.DB, error) {
	if db := s.dbs[account]; db != nil {
		return db, nil
	}
	db, err := awslocal.OpenAccountDB(s.dir, account)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "ecr", migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[account] = db
	return db, nil
}

func register[I, O any](s *Service, name string, op func(context.Context, *I) (*O, error)) {
	protocol.Register(s.table, name, func(ctx context.Context, in *I) (*O, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return op(ctx, in)
	})
}

type repositoryInput struct {
	RegistryID     string `json:"registryId,omitempty"`
	RepositoryName string `json:"repositoryName,omitempty"`
}

type repoRef struct{ account, region, name string }

func (r repoRef) key() string { return r.region + "/" + r.name }
func (r repoRef) arn() string {
	return "arn:aws:ecr:" + r.region + ":" + r.account + ":repository/" + r.name
}
func (r repoRef) path() string { return r.account + "/" + r.key() }
func (r repoRef) storageKey() string {
	return strings.TrimPrefix(registry.ManifestDigest([]byte(r.key())), "sha256:")
}

func (r repoRef) registryRepo() registry.Repository {
	return registry.Repository{Scope: r.account, Key: r.key(), Image: r.name, UploadKey: r.storageKey(), BlobKey: r.storageKey()}
}

var repositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*$`)

func validRepository(name string) bool {
	return len(name) >= 2 && len(name) <= 256 && repositoryPattern.MatchString(name)
}

func parseName(name, account, region string) (repoRef, bool) {
	parts := strings.SplitN(name, "/", 3)
	if len(parts) >= 2 && awslocal.ValidAccount(parts[0]) {
		if len(parts) != 3 || !awslocal.ValidRegion(parts[1]) {
			return repoRef{}, false
		}
		account, region, name = parts[0], parts[1], parts[2]
	}
	return repoRef{account, region, name}, validRepository(name)
}

func bad(code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalid(format string, args ...any) *protocol.Error {
	return bad("InvalidParameterException", format, args...)
}

func missingRepository(ref repoRef) *protocol.Error {
	return bad("RepositoryNotFoundException", "The repository with name '%s' does not exist in the registry with id '%s'", ref.name, ref.account)
}

func scope(ctx context.Context, account string) (repoRef, error) {
	c := protocol.CallerFrom(ctx)
	if account == "" {
		account = c.Account
	}
	if !awslocal.ValidAccount(account) {
		return repoRef{}, invalid("Invalid parameter at 'registryId' failed to satisfy constraint: '%s'.", account)
	}
	return repoRef{account: account, region: c.Region}, nil
}

func refFor(ctx context.Context, in repositoryInput) (repoRef, error) {
	ref, err := scope(ctx, in.RegistryID)
	if err != nil {
		return ref, err
	}
	if !validRepository(in.RepositoryName) {
		return ref, invalid("Invalid parameter at 'repositoryName' failed to satisfy constraint: '%s'.", in.RepositoryName)
	}
	ref.name = in.RepositoryName
	return ref, nil
}

func (s *Service) blobDir(account string) string {
	return filepath.Join(awslocal.AccountDir(s.dir, account), "ecr")
}

func (s *Service) Registry() http.Handler {
	return &registry.Handler{
		Lock: &s.mu, DB: s.db, Now: s.now, BlobDir: s.blobDir,
		InvalidName:     "Use ACCOUNT/REGION/REPOSITORY or REPOSITORY.",
		BlobDeleteError: "Remove images using the ECR API.",
		RestartName:     "aws-local",
		Resolve: func(p registry.Path, r *http.Request) (registry.Repository, error) {
			caller := protocol.CallerFrom(r.Context())
			ref, ok := parseName(p.Name, caller.Account, caller.Region)
			if !ok {
				return registry.Repository{}, registry.InvalidName
			}
			db, err := s.db(ref.account)
			if err == nil {
				err = s.resolveRepository(r, p, db, ref)
			}
			return ref.registryRepo(), err
		},
		ErrorMessage:   func(err error) string { return protocol.AsError(err).Message },
		CheckTag:       s.checkTag,
		DeleteManifest: deleteRegistryManifest,
	}
}

type authorizationInput struct {
	RegistryIDs []string `json:"registryIds"`
}
type authorizationData struct {
	Token    string        `json:"authorizationToken"`
	Endpoint string        `json:"proxyEndpoint"`
	Expires  protocol.Time `json:"expiresAt"`
}
type authorizationOutput struct {
	Data []authorizationData `json:"authorizationData"`
}

func (s *Service) authorization(ctx context.Context, in *authorizationInput) (*authorizationOutput, error) {
	ids := in.RegistryIDs
	if len(ids) == 0 {
		ids = []string{protocol.CallerFrom(ctx).Account}
	}
	out := &authorizationOutput{}
	for _, id := range ids {
		if !awslocal.ValidAccount(id) {
			return nil, invalid("Invalid registry ID '%s'.", id)
		}
		data := authorizationData{
			Token:    base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("AWS:aws-local-%s", id))),
			Endpoint: "http://" + s.host(ctx),
			Expires:  protocol.At(s.now().Add(12 * time.Hour)),
		}
		out.Data = append(out.Data, data)
	}
	return out, nil
}

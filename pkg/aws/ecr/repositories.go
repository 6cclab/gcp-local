package ecr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type document map[string]any
type empty struct{}

type tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type repositoryConfig struct {
	Mutability string         `json:"imageTagMutability,omitempty"`
	Exclusions []tagExclusion `json:"imageTagMutabilityExclusionFilters,omitempty"`
	Scanning   document       `json:"imageScanningConfiguration,omitempty"`
	Encryption document       `json:"encryptionConfiguration,omitempty"`
}

type tagExclusion struct {
	Type   string `json:"filterType"`
	Filter string `json:"filter"`
}

type repoData struct {
	repositoryConfig
	ARN        string        `json:"repositoryArn"`
	RegistryID string        `json:"registryId"`
	Name       string        `json:"repositoryName"`
	URI        string        `json:"repositoryUri"`
	Created    protocol.Time `json:"createdAt"`
}

type createInput struct {
	repositoryInput
	repositoryConfig
	Tags []tag `json:"tags"`
}

type repoOutput struct {
	Repository repoData `json:"repository"`
}

type describeRepositoriesInput struct {
	RegistryID string   `json:"registryId"`
	Names      []string `json:"repositoryNames"`
	pageInput
}

type describeRepositoriesOutput struct {
	Repositories []repoData `json:"repositories"`
	NextToken    string     `json:"nextToken,omitempty"`
}

type deleteInput struct {
	repositoryInput
	Force bool `json:"force"`
}

type pageInput struct {
	MaxResults int    `json:"maxResults"`
	NextToken  string `json:"nextToken"`
}

func (s *Service) registerRepositories() {
	register(s, "CreateRepository", s.createRepository)
	register(s, "DescribeRepositories", s.describeRepositories)
	register(s, "DeleteRepository", s.deleteRepository)
	register(s, "GetAuthorizationToken", s.authorization)
	register(s, "PutImageTagMutability", s.putMutability)
	register(s, "PutImageScanningConfiguration", s.putScanning)
}

func load(db *sql.DB, region, kind, name string, out any) error {
	var data []byte
	if err := db.QueryRow(`SELECT value FROM ecr_objects WHERE region=? AND kind=? AND name=?`, region, kind, name).Scan(&data); err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func save(db interface {
	Exec(string, ...any) (sql.Result, error)
}, region, kind, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO ecr_objects(region,kind,name,value) VALUES(?,?,?,?)
  ON CONFLICT(region,kind,name) DO UPDATE SET value=excluded.value`, region, kind, name, data)
	return err
}

func remove(db *sql.DB, region, kind, name string) error {
	_, err := db.Exec(`DELETE FROM ecr_objects WHERE region=? AND kind=? AND name=?`, region, kind, name)
	return err
}

func repository(db *sql.DB, ref repoRef) (repoData, error) {
	var repo repoData
	err := load(db, ref.region, "repository", ref.name, &repo)
	if errors.Is(err, sql.ErrNoRows) {
		err = missingRepository(ref)
	}
	return repo, err
}

func (s *Service) findRepository(ctx context.Context, in repositoryInput) (*sql.DB, repoRef, repoData, error) {
	ref, err := refFor(ctx, in)
	if err != nil {
		return nil, ref, repoData{}, err
	}
	db, err := s.db(ref.account)
	if err != nil {
		return nil, ref, repoData{}, err
	}
	repo, err := repository(db, ref)
	repo.URI = s.host(ctx) + "/" + ref.path()
	return db, ref, repo, err
}

func (s *Service) createRepository(ctx context.Context, in *createInput) (*repoOutput, error) {
	ref, err := refFor(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	db, err := s.db(ref.account)
	if err != nil {
		return nil, err
	}
	if _, err := repository(db, ref); err == nil {
		return nil, bad("RepositoryAlreadyExistsException", "The repository with name '%s' already exists in the registry with id '%s'", ref.name, ref.account)
	} else if protocol.AsError(err).Code != "RepositoryNotFoundException" {
		return nil, err
	}
	config := in.repositoryConfig
	if config.Mutability == "" {
		config.Mutability = "MUTABLE"
	}
	if err := validateMutability(config.Mutability, config.Exclusions); err != nil {
		return nil, err
	}
	if config.Scanning == nil {
		config.Scanning = document{"scanOnPush": false}
	}
	if config.Encryption == nil {
		config.Encryption = document{"encryptionType": "AES256"}
	}
	if err := validateTags(in.Tags); err != nil {
		return nil, err
	}
	repo := repoData{repositoryConfig: config, ARN: ref.arn(), RegistryID: ref.account, Name: ref.name, Created: protocol.At(s.now())}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := save(tx, ref.region, "repository", ref.name, repo); err != nil {
		return nil, err
	}
	if err := save(tx, ref.region, "tags", ref.name, in.Tags); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	repo.URI = s.host(ctx) + "/" + ref.path()
	return &repoOutput{repo}, nil
}

func (s *Service) describeRepositories(ctx context.Context, in *describeRepositoriesInput) (*describeRepositoriesOutput, error) {
	ref, err := scope(ctx, in.RegistryID)
	if err != nil {
		return nil, err
	}
	db, err := s.db(ref.account)
	if err != nil {
		return nil, err
	}
	names := in.Names
	if len(names) == 0 {
		names, err = objectNames(db, ref.region, "repository")
		if err != nil {
			return nil, err
		}
	}
	names, next, err := paginate(names, in.pageInput, 100, 1000)
	if err != nil {
		return nil, err
	}
	out := &describeRepositoriesOutput{Repositories: []repoData{}, NextToken: next}
	for _, name := range names {
		ref.name = name
		repo, err := repository(db, ref)
		if err != nil {
			return nil, err
		}
		repo.URI = s.host(ctx) + "/" + ref.path()
		out.Repositories = append(out.Repositories, repo)
	}
	return out, nil
}

func (s *Service) deleteRepository(ctx context.Context, in *deleteInput) (*repoOutput, error) {
	db, ref, repo, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if !in.Force {
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ar_manifests WHERE repo=?)`, ref.key()).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, bad("RepositoryNotEmptyException", "The repository with name '%s' in registry with id '%s' cannot be deleted because it still contains images", ref.name, ref.account)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, statement := range []string{`DELETE FROM ar_tags WHERE repo=?`, `DELETE FROM ar_manifests WHERE repo=?`} {
		if _, err := tx.Exec(statement, ref.key()); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM ecr_objects WHERE region=? AND name=? AND kind IN ('repository','tags','repositoryPolicy','lifecycle','preview')`, ref.region, ref.name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM ecr_objects WHERE region=? AND kind='scan' AND substr(name,1,length(?))=?`, ref.region, ref.name+"@", ref.name+"@"); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM ar_blobs WHERE digest LIKE ?`, ref.storageKey()+"/%"); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, kind := range []string{"repositories", "uploads"} {
		if err := os.RemoveAll(filepath.Join(s.blobDir(ref.account), kind, ref.storageKey())); err != nil {
			return nil, err
		}
	}
	return &repoOutput{repo}, nil
}

func objectNames(db *sql.DB, region, kind string) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM ecr_objects WHERE region=? AND kind=? ORDER BY name`, region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func validateMutability(mode string, exclusions []tagExclusion) error {
	switch mode {
	case "IMMUTABLE", "MUTABLE", "IMMUTABLE_WITH_EXCLUSION", "MUTABLE_WITH_EXCLUSION":
	default:
		return invalid("Invalid image tag mutability '%s'.", mode)
	}
	if strings.HasSuffix(mode, "_WITH_EXCLUSION") != (len(exclusions) > 0) || len(exclusions) > 5 {
		return invalid("Invalid image tag mutability exclusion filters.")
	}
	for _, exclusion := range exclusions {
		if exclusion.Type != "WILDCARD" || exclusion.Filter == "" || strings.Count(exclusion.Filter, "*") > 2 {
			return invalid("Invalid image tag mutability exclusion filter.")
		}
	}
	return nil
}

type configInput struct {
	repositoryInput
	repositoryConfig
}

type configOutput struct {
	repositoryInput
	repositoryConfig
}

func (s *Service) putMutability(ctx context.Context, in *configInput) (*configOutput, error) {
	db, ref, repo, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if err := validateMutability(in.Mutability, in.Exclusions); err != nil {
		return nil, err
	}
	repo.Mutability, repo.Exclusions = in.Mutability, in.Exclusions
	return &configOutput{repositoryInput{ref.account, ref.name}, repositoryConfig{Mutability: repo.Mutability, Exclusions: repo.Exclusions}}, save(db, ref.region, "repository", ref.name, repo)
}

func (s *Service) putScanning(ctx context.Context, in *configInput) (*configOutput, error) {
	db, ref, repo, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if in.Scanning == nil {
		return nil, invalid("imageScanningConfiguration is required.")
	}
	repo.Scanning = in.Scanning
	return &configOutput{repositoryInput{ref.account, ref.name}, repositoryConfig{Scanning: repo.Scanning}}, save(db, ref.region, "repository", ref.name, repo)
}

func mergeTags(current, added []tag, removed []string) []tag {
	values := map[string]string{}
	for _, t := range current {
		values[t.Key] = t.Value
	}
	for _, t := range added {
		values[t.Key] = t.Value
	}
	for _, key := range removed {
		delete(values, key)
	}
	sorted := make([]tag, 0, len(values))
	for key, value := range values {
		sorted = append(sorted, tag{key, value})
	}
	slices.SortFunc(sorted, func(a, b tag) int { return strings.Compare(a.Key, b.Key) })
	return sorted
}

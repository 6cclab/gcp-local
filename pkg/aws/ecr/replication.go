package ecr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/registry"
)

// ReplicationAuthorizer decides whether the source registry's account may act
// on a registry in another account: action is "ecr:ReplicateImage" or
// "ecr:CreateRepository", repositoryARN the destination repository, and
// registryPolicy the destination's registry policy ("" when it has none).
type ReplicationAuthorizer func(ctx context.Context, action, sourceAccount, repositoryARN, registryPolicy string) error

// SetReplicationAuthorization installs the IAM check of cross-account
// replication. Without it, any account may replicate to any other.
func (s *Service) SetReplicationAuthorization(authorize ReplicationAuthorizer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authorizeReplication = authorize
}

type replicationDestination struct {
	Region     string `json:"region"`
	RegistryID string `json:"registryId"`
}

type replicationFilter struct {
	Filter     string `json:"filter"`
	FilterType string `json:"filterType"`
}

type replicationRule struct {
	Destinations []replicationDestination `json:"destinations"`
	Filters      []replicationFilter      `json:"repositoryFilters"`
}

type replicationConfiguration struct {
	Rules []replicationRule `json:"rules"`
}

func decodeReplication(config document) (replicationConfiguration, error) {
	var out replicationConfiguration
	data, err := json.Marshal(config)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, invalid("Invalid replicationConfiguration: %s.", err.Error())
	}
	return out, nil
}

// validateReplication applies the limits of PutReplicationConfiguration: up to
// 25 destinations per rule, and 100 filters.
func validateReplication(config replicationConfiguration) error {
	if len(config.Rules) > 10 {
		return invalid("A replication configuration can have up to 10 rules.")
	}
	for _, rule := range config.Rules {
		if len(rule.Destinations) == 0 || len(rule.Destinations) > 25 {
			return invalid("A replication rule needs between 1 and 25 destinations.")
		}
		for _, destination := range rule.Destinations {
			if !awslocal.ValidRegion(destination.Region) || !awslocal.ValidAccount(destination.RegistryID) {
				return invalid("Invalid replication destination: region '%s', registryId '%s'.", destination.Region, destination.RegistryID)
			}
		}
		if len(rule.Filters) > 100 {
			return invalid("A replication rule can have up to 100 repository filters.")
		}
		for _, filter := range rule.Filters {
			if filter.FilterType != "PREFIX_MATCH" || filter.Filter == "" {
				return invalid("Invalid repository filter '%s': the filter type must be PREFIX_MATCH.", filter.Filter)
			}
		}
	}
	return nil
}

// replicationDestinations are the places an image of the repository goes: the
// destinations of every rule whose filters match its name (a rule with no
// filter matches all).
func replicationDestinations(config replicationConfiguration, name string) []replicationDestination {
	var out []replicationDestination
	for _, rule := range config.Rules {
		matched := len(rule.Filters) == 0
		for _, filter := range rule.Filters {
			if strings.HasPrefix(name, filter.Filter) {
				matched = true
			}
		}
		if !matched {
			continue
		}
		for _, destination := range rule.Destinations {
			if !slices.Contains(out, destination) {
				out = append(out, destination)
			}
		}
	}
	return out
}

// replicate copies the images pushed since each registry's replication
// configuration was set to the destinations its rules name. AWS replicates
// asynchronously after a push, so this runs on the service's ticks.
func (s *Service) replicate(ctx context.Context, db *sql.DB, account string) error {
	rows, err := db.Query(`SELECT region FROM ecr_objects WHERE kind='replication'`)
	if err != nil {
		return err
	}
	var regions []string
	for rows.Next() {
		var region string
		if err := rows.Scan(&region); err != nil {
			rows.Close()
			return err
		}
		regions = append(regions, region)
	}
	rows.Close()
	for _, region := range regions {
		var raw document
		var since int64
		if err := load(db, region, "replication", "", &raw); err != nil {
			return err
		}
		if err := load(db, region, "replicationSince", "", &since); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		config, err := decodeReplication(raw)
		if err != nil || len(config.Rules) == 0 {
			continue
		}
		names, err := objectNames(db, region, "repository")
		if err != nil {
			return err
		}
		for _, name := range names {
			source := repoRef{account, region, name}
			for _, destination := range replicationDestinations(config, name) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := s.replicateRepository(ctx, db, source, destination, time.UnixMilli(since)); err != nil {
					s.reportReplication(source, destination, err)
				}
			}
		}
	}
	return nil
}

// reportReplication logs a replication failure once, until it changes.
func (s *Service) reportReplication(source repoRef, destination replicationDestination, err error) {
	if s.replicationErrors == nil {
		s.replicationErrors = map[string]string{}
	}
	key := source.path() + " -> " + destination.RegistryID + "/" + destination.Region
	if s.replicationErrors[key] != err.Error() {
		s.replicationErrors[key] = err.Error()
		log.Printf("ecr: replicate %s: %v", key, err)
	}
}

func (s *Service) replicateRepository(ctx context.Context, srcDB *sql.DB, source repoRef, destination replicationDestination, since time.Time) error {
	digests, err := imageDigests(srcDB, source)
	if err != nil {
		return err
	}
	target := repoRef{destination.RegistryID, destination.Region, source.name}
	if target == source {
		return nil
	}
	var dstDB *sql.DB
	for _, digest := range digests {
		stored, err := registry.GetManifest(srcDB, source.registryRepo(), digest)
		if err != nil {
			return err
		}
		if stored.Created.Before(since) {
			continue
		}
		tags, err := registry.Tags(srcDB, source.registryRepo(), digest)
		if err != nil {
			return err
		}
		state := source.name + "@" + digest + "@" + target.account + "/" + target.region
		var done []string
		err = load(srcDB, source.region, "replicated", state, &done)
		if err == nil && slices.Equal(done, tags) {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if dstDB == nil {
			if dstDB, err = s.prepareDestination(ctx, source, target); err != nil {
				return err
			}
		}
		if err := s.copyImage(srcDB, source, dstDB, target, stored, tags); err != nil {
			return fmt.Errorf("copy %s: %w", digest, err)
		}
		if err := save(srcDB, source.region, "replicated", state, tags); err != nil {
			return err
		}
	}
	return nil
}

// prepareDestination returns the destination registry's database, after the
// cross-account checks and with the destination repository created (from a
// REPLICATION creation template) if it doesn't exist.
func (s *Service) prepareDestination(ctx context.Context, source, target repoRef) (*sql.DB, error) {
	dstDB, err := s.db(target.account)
	if err != nil {
		return nil, err
	}
	_, err = repository(dstDB, target)
	missing := err != nil
	if err != nil && protocol.AsError(err).Code != "RepositoryNotFoundException" {
		return nil, err
	}
	if source.account != target.account && s.authorizeReplication != nil {
		var policy string
		if err := load(dstDB, target.region, "registryPolicy", "", &policy); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		actions := []string{"ecr:ReplicateImage"}
		if missing {
			actions = append(actions, "ecr:CreateRepository")
		}
		for _, action := range actions {
			if err := s.authorizeReplication(ctx, action, source.account, target.arn(), policy); err != nil {
				return nil, err
			}
		}
	}
	if missing {
		if err := s.createFromTemplate(dstDB, target, forReplication, s.now()); err != nil {
			return nil, err
		}
	}
	return dstDB, nil
}

// copyImage copies a manifest, the manifests an index lists, and their
// blobs, then sets the tags the source had.
func (s *Service) copyImage(srcDB *sql.DB, source repoRef, dstDB *sql.DB, target repoRef, stored registry.StoredManifest, tags []string) error {
	if err := s.copyManifest(srcDB, source, dstDB, target, stored); err != nil {
		return err
	}
	for _, tag := range tags {
		if err := registry.SetTag(dstDB, target.registryRepo(), tag, stored.Digest); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) copyManifest(srcDB *sql.DB, source repoRef, dstDB *sql.DB, target repoRef, stored registry.StoredManifest) error {
	manifest, _, err := registry.ParseManifest(stored.Content, stored.MediaType)
	if err != nil {
		return err
	}
	if registry.IsIndex(stored.MediaType) {
		for _, entry := range manifest.Manifests {
			child, err := registry.GetManifest(srcDB, source.registryRepo(), entry.Digest)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := s.copyManifest(srcDB, source, dstDB, target, child); err != nil {
				return err
			}
		}
	} else {
		for _, blob := range manifest.Blobs() {
			if err := s.copyBlob(srcDB, source, dstDB, target, blob.Digest); err != nil {
				return err
			}
		}
	}
	_, err = registry.PutManifest(dstDB, target.registryRepo(), stored.Digest, stored.Content, stored.MediaType, s.now(), nil)
	return err
}

func (s *Service) copyBlob(srcDB *sql.DB, source repoRef, dstDB *sql.DB, target repoRef, digest string) error {
	dst := s.files(target)
	if dst.HasBlob(dstDB, digest) {
		return nil
	}
	file, err := os.Open(s.files(source).BlobPath(digest))
	if err != nil {
		return err
	}
	defer file.Close()
	id, err := dst.Start()
	if err != nil {
		return err
	}
	if _, err := dst.Append(id, 0, file); err != nil {
		return err
	}
	_, err = dst.Complete(dstDB, id, digest, s.now())
	return err
}

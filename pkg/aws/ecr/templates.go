package ecr

import (
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Purposes a repository creation template applies for.
const (
	forReplication = "REPLICATION"
	forPullThrough = "PULL_THROUGH_CACHE"
	forPush        = "CREATE_ON_PUSH"
)

// templateCovers reports whether a template prefix covers a repository name:
// "ROOT" covers every repository, and any other prefix the repositories under
// it ("prod" covers "prod/api", not "production/api").
func templateCovers(prefix, name string) bool {
	return prefix == "ROOT" || strings.HasPrefix(name, strings.TrimSuffix(prefix, "/")+"/")
}

// templateFor returns the template that applies to a new repository for a
// purpose: of those that cover the name and list the purpose, the one with
// the longest prefix, with ROOT last.
func templateFor(db *sql.DB, region, name, purpose string) (templateData, bool, error) {
	prefixes, err := objectNames(db, region, "template")
	if err != nil {
		return templateData{}, false, err
	}
	var best templateData
	found := false
	for _, prefix := range prefixes {
		if !templateCovers(prefix, name) {
			continue
		}
		var candidate templateData
		if err := load(db, region, "template", prefix, &candidate); err != nil {
			return templateData{}, false, err
		}
		if !slices.Contains(candidate.AppliedFor, purpose) {
			continue
		}
		if !found || best.Prefix == "ROOT" || (candidate.Prefix != "ROOT" && len(candidate.Prefix) > len(best.Prefix)) {
			best, found = candidate, true
		}
	}
	return best, found, nil
}

// createFromTemplate makes a repository the way AWS does when it creates one
// itself (replication, pull through cache, push to a repository that doesn't
// exist yet): with the settings of the creation template that applies, or the
// defaults of CreateRepository when none does.
func (s *Service) createFromTemplate(db *sql.DB, ref repoRef, purpose string, now time.Time) error {
	template, ok, err := templateFor(db, ref.region, ref.name, purpose)
	if err != nil {
		return err
	}
	config := repositoryConfig{Mutability: "MUTABLE", Scanning: document{"scanOnPush": false}, Encryption: document{"encryptionType": "AES256"}}
	var tags []tag
	if ok {
		if template.Mutability != "" {
			config.Mutability, config.Exclusions = template.Mutability, template.Exclusions
		}
		if template.Encryption != nil {
			config.Encryption = template.Encryption
		}
		tags = template.Tags
	}
	repo := repoData{repositoryConfig: config, ARN: ref.arn(), RegistryID: ref.account, Name: ref.name, Created: protocol.At(now)}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := save(tx, ref.region, "repository", ref.name, repo); err != nil {
		return err
	}
	if err := save(tx, ref.region, "tags", ref.name, tags); err != nil {
		return err
	}
	if ok && template.RepositoryPolicy != nil {
		if err := save(tx, ref.region, "repositoryPolicy", ref.name, *template.RepositoryPolicy); err != nil {
			return err
		}
	}
	if ok && template.LifecyclePolicy != nil {
		if err := save(tx, ref.region, "lifecycle", ref.name, lifecycleRecord{Text: *template.LifecyclePolicy, Next: now.Add(24 * time.Hour)}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

package artifactregistry

// Cleanup policies. Once a day on the service clock, each repository that
// has policies deletes the versions its DELETE policies match and its KEEP
// policies don't. With cleanupPolicyDryRun set it only records what it would
// have deleted. Artifact Registry writes that to Cloud Audit Logs; here it
// is CleanupLog.

import (
	"database/sql"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// cleanupEvery is how often a repository's policies run.
const cleanupEvery = 24 * time.Hour

// candidate is a version a policy can match.
type candidate struct {
	pkg, version string
	created      time.Time
	tags         []string
}

func (c candidate) name(n repoName) string { return versionResource(n, c.pkg, c.version) }

// Tick runs what is due on the service clock: each repository's cleanup
// policies, a day after they last ran.
func (s *Service) Tick() error {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, project := range projects {
		db, err := s.db(project)
		if err != nil {
			return err
		}
		rows, err := db.Query(`SELECT spec FROM ar_repositories ORDER BY name`)
		if err != nil {
			return err
		}
		var repos []*artifactregistrypb.Repository
		for rows.Next() {
			var spec string
			rows.Scan(&spec)
			repo := &artifactregistrypb.Repository{}
			if protojson.Unmarshal([]byte(spec), repo) == nil && len(repo.CleanupPolicies) > 0 {
				repos = append(repos, repo)
			}
		}
		rows.Close()
		for _, repo := range repos {
			if err := s.cleanupLocked(db, repo); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) cleanupLocked(db *sql.DB, repo *artifactregistrypb.Repository) error {
	var last string
	db.QueryRow(`SELECT last_run FROM ar_cleanup_runs WHERE repo = ?`, repo.Name).Scan(&last)
	since := repo.CreateTime.AsTime()
	if last != "" {
		since = ptime(last)
	}
	now := s.now()
	if now.Sub(since) < cleanupEvery {
		return nil
	}
	n, err := parseRepo(repo.Name)
	if err != nil {
		return err
	}
	cands, err := s.candidatesLocked(db, repo, n)
	if err != nil {
		return err
	}
	var dryRun []CleanupEvent
	for _, c := range cleanupVersions(repo.CleanupPolicies, cands, now) {
		if _, err := db.Exec(`INSERT INTO ar_cleanup_log (repo, time, version, dry_run) VALUES (?, ?, ?, ?)`,
			repo.Name, tstr(now), c.name(n), repo.CleanupPolicyDryRun); err != nil {
			return err
		}
		if repo.CleanupPolicyDryRun {
			dryRun = append(dryRun, CleanupEvent{Time: now, Version: c.name(n), DryRun: true})
			continue
		}
		if repo.Format == artifactregistrypb.Repository_DOCKER {
			err = s.deleteManifestLocked(db, n, c.pkg, c.version)
		} else {
			err = deleteVersionRows(db, repo.Name, c.pkg, c.version)
		}
		if err != nil {
			return err
		}
	}
	_, err = db.Exec(`INSERT INTO ar_cleanup_runs (repo, last_run) VALUES (?, ?) ON CONFLICT (repo) DO UPDATE SET last_run = excluded.last_run`, repo.Name, tstr(now))
	if err == nil && len(dryRun) > 0 && s.connections.CleanupAudit != nil {
		s.connections.CleanupAudit(dryRun)
	}
	return err
}

// candidatesLocked lists a repository's versions: Docker images by digest,
// everything else from the generic store.
func (s *Service) candidatesLocked(db *sql.DB, repo *artifactregistrypb.Repository, n repoName) ([]candidate, error) {
	var out []candidate
	if repo.Format == artifactregistrypb.Repository_DOCKER {
		ms, err := s.manifestsLocked(db, repo.Name, "")
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			out = append(out, candidate{pkg: m.image, version: m.digest, created: m.created, tags: m.tags})
		}
		return out, nil
	}
	vs, err := listVersionRows(db, repo.Name, "")
	if err != nil {
		return nil, err
	}
	tags := map[string]map[string]string{}
	for _, v := range vs {
		if _, ok := tags[v.Pkg]; !ok {
			tags[v.Pkg] = packageTags(db, repo.Name, v.Pkg)
		}
		out = append(out, candidate{pkg: v.Pkg, version: v.Version, created: v.Created, tags: tagsFor(tags[v.Pkg], v.Version)})
	}
	return out, nil
}

// cleanupVersions picks the versions to delete: those a DELETE policy
// matches, minus those a KEEP policy matches. A KEEP policy that counts
// (mostRecentVersions) keeps the newest versions of each package it names.
func cleanupVersions(policies map[string]*artifactregistrypb.CleanupPolicy, cands []candidate, now time.Time) []candidate {
	ids := make([]string, 0, len(policies))
	for id := range policies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	type key struct{ pkg, version string }
	keep := map[key]bool{}
	del := map[key]bool{}
	for _, id := range ids {
		p := policies[id]
		switch p.GetAction() {
		case artifactregistrypb.CleanupPolicy_KEEP:
			if recent := p.GetMostRecentVersions(); recent != nil {
				byPkg := map[string][]candidate{}
				for _, c := range cands {
					if prefixed(c.pkg, recent.PackageNamePrefixes) {
						byPkg[c.pkg] = append(byPkg[c.pkg], c)
					}
				}
				for _, list := range byPkg {
					sort.Slice(list, func(i, j int) bool {
						if !list[i].created.Equal(list[j].created) {
							return list[i].created.After(list[j].created)
						}
						return list[i].version > list[j].version
					})
					for i := 0; i < len(list) && int32(i) < recent.GetKeepCount(); i++ {
						keep[key{list[i].pkg, list[i].version}] = true
					}
				}
			}
			if cond := p.GetCondition(); cond != nil {
				for _, c := range cands {
					if matches(cond, c, now) {
						keep[key{c.pkg, c.version}] = true
					}
				}
			}
		case artifactregistrypb.CleanupPolicy_DELETE:
			if cond := p.GetCondition(); cond != nil {
				for _, c := range cands {
					if matches(cond, c, now) {
						del[key{c.pkg, c.version}] = true
					}
				}
			}
		}
	}
	var out []candidate
	for _, c := range cands {
		k := key{c.pkg, c.version}
		if del[k] && !keep[k] {
			out = append(out, c)
		}
	}
	return out
}

func prefixed(s string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// matches says whether every part of a condition holds for a version.
func matches(c *artifactregistrypb.CleanupPolicyCondition, v candidate, now time.Time) bool {
	switch c.GetTagState() {
	case artifactregistrypb.CleanupPolicyCondition_TAGGED:
		if len(v.tags) == 0 {
			return false
		}
	case artifactregistrypb.CleanupPolicyCondition_UNTAGGED:
		if len(v.tags) > 0 {
			return false
		}
	}
	if len(c.TagPrefixes) > 0 {
		found := false
		for _, t := range v.tags {
			found = found || prefixed(t, c.TagPrefixes)
		}
		if !found {
			return false
		}
	}
	if !prefixed(v.version, c.VersionNamePrefixes) || !prefixed(v.pkg, c.PackageNamePrefixes) {
		return false
	}
	age := now.Sub(v.created)
	if c.OlderThan != nil && age <= c.OlderThan.AsDuration() {
		return false
	}
	if c.NewerThan != nil && age >= c.NewerThan.AsDuration() {
		return false
	}
	return true
}

// CleanupEvent is a version a repository's cleanup policies deleted, or
// with a dry run would have.
type CleanupEvent struct {
	Time    time.Time
	Version string // the version's resource name
	DryRun  bool
}

// CleanupLog lists what a repository's cleanup policies deleted, oldest first.
func (s *Service) CleanupLog(repository string) ([]CleanupEvent, error) {
	n, err := parseRepo(repository)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT time, version, dry_run FROM ar_cleanup_log WHERE repo = ? ORDER BY id`, n.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CleanupEvent
	for rows.Next() {
		var t, v string
		var dry bool
		if err := rows.Scan(&t, &v, &dry); err != nil {
			return nil, err
		}
		out = append(out, CleanupEvent{ptime(t), v, dry})
	}
	return out, rows.Err()
}

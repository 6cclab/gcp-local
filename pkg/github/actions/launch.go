package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ActionSource finds and downloads actions. GitHubActions is the real one;
// tests use a fake.
type ActionSource interface {
	// Resolve turns a ref (a tag, a branch or a commit) of owner/repo into
	// a commit SHA.
	Resolve(ctx context.Context, repo, ref string) (string, error)
	// Tarball writes the repository's tarball at sha to w, as GitHub serves
	// it: gzipped, everything under one top directory.
	Tarball(ctx context.Context, repo, sha string, w io.Writer) error
}

// GitHubActions downloads actions from github.com: refs through git
// ls-remote, so no API token or rate limit is involved, and tarballs from
// codeload.github.com.
type GitHubActions struct {
	// Client downloads tarballs; http.DefaultClient if nil.
	Client *http.Client
}

var sha1Pattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (g GitHubActions) Resolve(ctx context.Context, repo, ref string) (string, error) {
	if sha1Pattern.MatchString(ref) {
		return ref, nil
	}
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "https://github.com/"+repo+".git",
		"refs/tags/"+ref, "refs/tags/"+ref+"^{}", "refs/heads/"+ref)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	// Never prompt for credentials: a missing or private repository fails.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("look up %s@%s on github.com: %v: %s", repo, ref, err, strings.TrimSpace(errOut.String()))
	}
	// A peeled tag (^{}) is the commit an annotated tag points at; prefer
	// it, then the tag, then a branch.
	found := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		sha, name, ok := strings.Cut(line, "\t")
		if ok {
			found[name] = sha
		}
	}
	for _, name := range []string{"refs/tags/" + ref + "^{}", "refs/tags/" + ref, "refs/heads/" + ref} {
		if sha := found[name]; sha != "" {
			return sha, nil
		}
	}
	return "", fmt.Errorf("github.com/%s has no tag or branch %s", repo, ref)
}

func (g GitHubActions) Tarball(ctx context.Context, repo, sha string, w io.Writer) error {
	client := g.Client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://codeload.github.com/"+repo+"/tar.gz/"+sha, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s@%s: %w", repo, sha, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s@%s: github.com answered %s", repo, sha, res.Status)
	}
	_, err = io.Copy(w, res.Body)
	return err
}

// actionCache keeps downloaded action tarballs under dir, as
// dir/<owner>/<repo>/<sha>.tar.gz, and the SHA each ref last resolved to,
// so actions already downloaded work offline.
type actionCache struct {
	source ActionSource
	dir    string

	mu    sync.Mutex
	locks map[string]*sync.Mutex // one download at a time per tarball
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// resolve finds the commit a ref of an action's repository is at, from
// github.com, or from the last time it was resolved when github.com can't
// be reached.
func (c *actionCache) resolve(ctx context.Context, repo, ref string) (string, error) {
	if !repoPattern.MatchString(repo) || strings.Contains(repo, "..") {
		return "", fmt.Errorf("%q isn't an owner/repo name", repo)
	}
	refFile := filepath.Join(c.dir, repo, "refs", url64(ref))
	sha, err := c.source.Resolve(ctx, repo, ref)
	if err != nil {
		if saved, readErr := os.ReadFile(refFile); readErr == nil {
			return strings.TrimSpace(string(saved)), nil
		}
		return "", err
	}
	if os.MkdirAll(filepath.Dir(refFile), 0o755) == nil {
		os.WriteFile(refFile, []byte(sha+"\n"), 0o644)
	}
	return sha, nil
}

// tarball returns the path of an action's tarball, downloading it the first
// time.
func (c *actionCache) tarball(ctx context.Context, repo, sha string) (string, error) {
	if !repoPattern.MatchString(repo) || strings.Contains(repo, "..") || !sha1Pattern.MatchString(sha) {
		return "", fmt.Errorf("%s@%s isn't an action commit", repo, sha)
	}
	path := filepath.Join(c.dir, repo, sha+".tar.gz")
	c.mu.Lock()
	if c.locks == nil {
		c.locks = map[string]*sync.Mutex{}
	}
	lock := c.locks[path]
	if lock == nil {
		lock = &sync.Mutex{}
		c.locks[path] = lock
	}
	c.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), sha+".*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if err := c.source.Tarball(ctx, repo, sha, tmp); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

// url64 names a file after a ref, which may hold slashes.
func url64(s string) string {
	return strings.NewReplacer("/", "%2F", "\\", "%5C").Replace(s)
}

// launch answers the runner's Launch call: where to download each action
// a job uses (Sdk/WebApi/WebApi/LaunchContracts.cs). The keys are
// owner/repo@ref, as the runner looks them up.
func (s *Service) launch(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byJobToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	var req struct {
		Actions []struct {
			Action  string `json:"action"`
			Version string `json:"version"`
		} `json:"actions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	out := map[string]any{}
	errs := map[string]any{}
	for _, a := range req.Actions {
		key := a.Action + "@" + a.Version
		sha, err := s.actions.resolve(ctx, a.Action, a.Version)
		if err != nil {
			errs[key] = map[string]any{"message": err.Error()}
			continue
		}
		out[key] = map[string]any{
			"name": a.Action, "resolved_name": a.Action, "resolved_sha": sha, "version": a.Version,
			"tar_url": s.baseURL + actionsPath + a.Action + "/" + sha + ".tar.gz",
		}
	}
	if len(errs) > 0 {
		// 422 with the reasons: the runner shows them and doesn't retry
		// (Sdk/WebApi/WebApi/LaunchHttpClient.cs).
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"errors": errs})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"actions": out})
}

// actionTarball serves an action's tarball from the cache, downloading it
// the first time.
func (s *Service) actionTarball(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("owner") + "/" + r.PathValue("repo")
	sha, found := strings.CutSuffix(r.PathValue("file"), ".tar.gz")
	if !found {
		http.NotFound(w, r)
		return
	}
	path, err := s.actions.tarball(r.Context(), repo, sha)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, context.Canceled) {
			status = http.StatusRequestTimeout
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeFile(w, r, path)
}

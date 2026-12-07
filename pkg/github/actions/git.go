package actions

import (
	"bytes"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// fillFromGit fills in what a run request leaves out from the working
// tree: the branch, the commit and the owner/name of the origin remote.
func fillFromGit(req *RunRequest) error {
	if req.Dir == "" {
		return fmt.Errorf("say which repository to run: dir is empty")
	}
	if !filepath.IsAbs(req.Dir) {
		return fmt.Errorf("dir %q isn't an absolute path", req.Dir)
	}
	if _, err := git(req.Dir, "rev-parse", "--git-dir"); err != nil {
		return fmt.Errorf("%s isn't a git repository", req.Dir)
	}
	if req.Ref == "" {
		branch, err := git(req.Dir, "symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			return fmt.Errorf("%s isn't on a branch (detached HEAD?): pass a ref", req.Dir)
		}
		req.Ref = branch
	} else if !strings.HasPrefix(req.Ref, "refs/") {
		req.Ref = "refs/heads/" + req.Ref
	}
	if req.SHA == "" {
		sha, err := git(req.Dir, "rev-parse", "HEAD")
		if err != nil {
			return fmt.Errorf("%s has no commit yet: %w", req.Dir, err)
		}
		req.SHA = sha
	}
	if req.Repository == "" {
		req.Repository = "local/" + filepath.Base(req.Dir)
		if url, err := git(req.Dir, "remote", "get-url", "origin"); err == nil {
			if repo := RepositoryFromRemote(url); repo != "" {
				req.Repository = repo
			}
		}
	}
	return nil
}

var remotePattern = regexp.MustCompile(`[:/]([^/:]+)/([^/]+?)(\.git)?/?$`)

// RepositoryFromRemote is owner/name from a remote URL
// (git@github.com:acme/app.git, https://github.com/acme/app), or "".
func RepositoryFromRemote(url string) string {
	m := remotePattern.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return ""
	}
	return m[1] + "/" + m[2]
}

func git(dir string, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

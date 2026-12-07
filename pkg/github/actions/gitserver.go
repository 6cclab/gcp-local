package actions

import (
	"encoding/base64"
	"net/http"
	"net/http/cgi"
	"os/exec"
	"strings"
)

// gitRepo serves a run's repository over git's smart HTTP protocol, read
// only, so actions/checkout clones it from github.server_url as it would
// from GitHub. Git's own http-backend does the serving. The repository is
// the local one the run started from: checkout fetches the run's commit,
// which is there.
//
// A job's clone is authenticated with its GITHUB_TOKEN (checkout sends it
// as basic auth); that names the job, and so the repository directory.
func (s *Service) gitRepo(w http.ResponseWriter, r *http.Request) {
	j := s.gitJob(r)
	if j == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="github-local"`)
		http.Error(w, "authenticate with the job's GITHUB_TOKEN", http.StatusUnauthorized)
		return
	}
	repo := strings.TrimSuffix(r.PathValue("owner")+"/"+r.PathValue("repo"), ".git")
	if !strings.EqualFold(repo, j.run.Repository) {
		http.NotFound(w, r)
		return
	}
	if r.Method == "GET" && r.URL.Query().Get("service") != "git-upload-pack" {
		// Pushes and the dumb protocol aren't served.
		http.Error(w, "github-local serves fetches only", http.StatusForbidden)
		return
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, "git isn't installed on this machine", http.StatusInternalServerError)
		return
	}
	prefix := "/" + r.PathValue("owner") + "/" + r.PathValue("repo")
	h := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Root: prefix,
		Env: []string{
			"GIT_PROJECT_ROOT=" + j.run.gitDir,
			"GIT_HTTP_EXPORT_ALL=1",
			// checkout fetches the run's commit by SHA.
			"GIT_CONFIG_COUNT=2",
			"GIT_CONFIG_KEY_0=uploadpack.allowAnySHA1InWant", "GIT_CONFIG_VALUE_0=true",
			"GIT_CONFIG_KEY_1=safe.directory", "GIT_CONFIG_VALUE_1=*",
		},
		InheritEnv: []string{"PATH", "HOME"},
	}
	h.ServeHTTP(w, r)
}

// gitJob finds the job whose GITHUB_TOKEN a git request carries.
func (s *Service) gitJob(r *http.Request) *Job {
	auth, found := strings.CutPrefix(r.Header.Get("Authorization"), "Basic ")
	if !found {
		// Git sends credentials only after a 401, unless checkout already
		// configured them as an extra header (it does).
		auth, found = strings.CutPrefix(r.Header.Get("Authorization"), "basic ")
		if !found {
			return nil
		}
	}
	raw, err := base64.StdEncoding.DecodeString(auth)
	if err != nil {
		return nil
	}
	_, token, _ := strings.Cut(string(raw), ":")
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byGitHubToken[token]
}

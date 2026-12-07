package actions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeActions serves actions from memory, and counts what it was asked.
type fakeActions struct {
	mu        sync.Mutex
	refs      map[string]string // repo@ref -> sha
	offline   bool
	downloads int
}

func (f *fakeActions) Resolve(_ context.Context, repo, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offline {
		return "", errors.New("github.com can't be reached")
	}
	if sha := f.refs[repo+"@"+ref]; sha != "" {
		return sha, nil
	}
	return "", fmt.Errorf("github.com/%s has no tag or branch %s", repo, ref)
}

func (f *fakeActions) Tarball(_ context.Context, repo, sha string, w io.Writer) error {
	f.mu.Lock()
	f.downloads++
	f.mu.Unlock()
	_, err := io.WriteString(w, "tarball of "+repo+"@"+sha)
	return err
}

const checkoutSHA = "11d5960a326750d5838078e36cf38b85af677262"

// launchService is a service with one job whose access token is returned,
// and a server for its runner endpoints.
func launchService(t *testing.T, source ActionSource) (*Service, *httptest.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Options{BaseURL: "http://" + ln.Addr().String(), Actions: source, ActionCacheDir: t.TempDir(), Image: func([]string) string { return "" }})
	t.Cleanup(svc.Close)
	srv := httptest.NewUnstartedServer(svc.RunnerHandler())
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	j := &Job{ID: "a", jobToken: "job-token", run: &Run{}}
	svc.mu.Lock()
	svc.byJobToken[j.jobToken] = j
	svc.mu.Unlock()
	return svc, srv, j.jobToken
}

func post(t *testing.T, url, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, strings.NewReader(string(data)))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res, out
}

func TestLaunchResolvesAndServesActions(t *testing.T) {
	source := &fakeActions{refs: map[string]string{"actions/checkout@v4": checkoutSHA}}
	_, srv, token := launchService(t, source)
	resolveURL := srv.URL + "/actions/build/plan/jobs/job/runnerresolve/actions"

	res, out := post(t, resolveURL, token, map[string]any{"actions": []any{map[string]any{"action": "actions/checkout", "version": "v4"}}})
	if res.StatusCode != 200 {
		t.Fatalf("resolve: %d %v", res.StatusCode, out)
	}
	info := out["actions"].(map[string]any)["actions/checkout@v4"].(map[string]any)
	wantURL := srv.URL + "/_runner/actions/actions/checkout/" + checkoutSHA + ".tar.gz"
	if info["resolved_sha"] != checkoutSHA || info["tar_url"] != wantURL || info["version"] != "v4" {
		t.Errorf("download info = %v", info)
	}

	// The tarball comes from the source once, then from the cache.
	for range 2 {
		res, err := http.Get(wantURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(body) != "tarball of actions/checkout@"+checkoutSHA {
			t.Errorf("tarball: %d %q", res.StatusCode, body)
		}
	}
	source.mu.Lock()
	downloads := source.downloads
	source.mu.Unlock()
	if downloads != 1 {
		t.Errorf("downloaded %d times, want once", downloads)
	}

	// Offline, a ref resolved before still resolves.
	source.mu.Lock()
	source.offline = true
	source.mu.Unlock()
	if res, out := post(t, resolveURL, token, map[string]any{"actions": []any{map[string]any{"action": "actions/checkout", "version": "v4"}}}); res.StatusCode != 200 {
		t.Errorf("offline resolve of a known ref: %d %v", res.StatusCode, out)
	}
}

func TestLaunchUnknownAction(t *testing.T) {
	_, srv, token := launchService(t, &fakeActions{})
	res, out := post(t, srv.URL+"/actions/build/p/jobs/j/runnerresolve/actions", token,
		map[string]any{"actions": []any{map[string]any{"action": "acme/missing", "version": "v1"}}})
	// 422 with a message per action: the runner shows it and doesn't retry.
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", res.StatusCode)
	}
	msg := out["errors"].(map[string]any)["acme/missing@v1"].(map[string]any)["message"]
	if msg != "github.com/acme/missing has no tag or branch v1" {
		t.Errorf("message = %v", msg)
	}
}

func TestLaunchNeedsTheJobToken(t *testing.T) {
	_, srv, _ := launchService(t, &fakeActions{})
	res, _ := post(t, srv.URL+"/actions/build/p/jobs/j/runnerresolve/actions", "nope", map[string]any{})
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("status %d, want 403", res.StatusCode)
	}
}

func TestActionTarballRejectsBadPaths(t *testing.T) {
	_, srv, _ := launchService(t, &fakeActions{})
	for _, path := range []string{
		"/_runner/actions/actions/checkout/v4.tar.gz",                        // a ref, not a SHA
		"/_runner/actions/actions/checkout/" + checkoutSHA,                   // no .tar.gz
		"/_runner/actions/..%2F..%2Fetc/checkout/" + checkoutSHA + ".tar.gz", // escapes the cache
	} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode == 200 {
			t.Errorf("%s: served", path)
		}
	}
}

// TestGitServesTheRunsRepository clones a run's repository the way
// actions/checkout does: with the job's GITHUB_TOKEN as basic auth, fetching
// the run's commit by SHA.
func TestGitServesTheRunsRepository(t *testing.T) {
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "first"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	sha, _ := git(repo, "rev-parse", "HEAD")
	gitDir, _ := git(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	svc, srv, _ := launchService(t, &fakeActions{})
	j := &Job{ID: "a", githubToken: "ghs_test", run: &Run{Repository: "acme/demo", gitDir: gitDir}}
	svc.mu.Lock()
	svc.byGitHubToken[j.githubToken] = j
	svc.mu.Unlock()

	clone := t.TempDir()
	run := func(env []string, args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"-C", clone}, args...)...)
		cmd.Env = append(os.Environ(), append(env, "GIT_TERMINAL_PROMPT=0")...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(nil, "init", "-q"); err != nil {
		t.Fatal(out)
	}
	url := srv.URL + "/acme/demo"
	auth := "AUTHORIZATION: basic " + base64Auth("x-access-token:ghs_test")
	if out, err := run(nil, "-c", "http.extraheader="+auth, "-c", "protocol.version=2", "fetch", "--depth=1", url, "+"+sha+":refs/remotes/origin/main"); err != nil {
		t.Fatalf("fetch by SHA: %v\n%s", err, out)
	}
	if got, _ := run(nil, "rev-parse", "refs/remotes/origin/main"); strings.TrimSpace(got) != sha {
		t.Errorf("fetched %s, want %s", got, sha)
	}

	// Without the token, or for another repository, nothing is served.
	if out, err := run(nil, "fetch", url, "main"); err == nil {
		t.Errorf("fetch without a token worked: %s", out)
	}
	if out, err := run(nil, "-c", "http.extraheader="+auth, "fetch", srv.URL+"/acme/other", "main"); err == nil {
		t.Errorf("fetch of another repository worked: %s", out)
	}
	// Pushes aren't served.
	if out, err := run(nil, "-c", "http.extraheader="+auth, "push", url, "refs/remotes/origin/main:refs/heads/x"); err == nil {
		t.Errorf("push worked: %s", out)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "refs/heads/x")); err == nil {
		t.Error("the push created a branch")
	}
}

func base64Auth(s string) string {
	return strings.TrimSpace(encodeBase64(s))
}

func encodeBase64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

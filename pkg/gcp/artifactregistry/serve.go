package artifactregistry

// What the native tools talk to. On Google Cloud each format has a host of
// its own (LOCATION-npm.pkg.dev, LOCATION-maven.pkg.dev, ...). Locally they
// share the registry's port under a prefix:
//
//	/npm/PROJECT/REPOSITORY/...
//	/maven/PROJECT/REPOSITORY/...
//	/python/PROJECT/REPOSITORY/...    (simple index at .../simple/)
//	/go/PROJECT/REPOSITORY/...        (the GOPROXY URL)
//	/apt/projects/PROJECT/dists/REPOSITORY/...
//	/yum/projects/PROJECT/REPOSITORY/...
//
// Standard repositories read and write the generic store. Remote
// repositories answer from what they cached and fetch the rest from their
// upstream. Virtual repositories read through their upstream repositories,
// highest priority first.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const (
	maxUpload = 512 << 20
	// metadataTTL is how long a remote repository trusts an upstream's
	// index (a packument, a simple page, maven-metadata.xml) before asking
	// again. Files are cached for good.
	metadataTTL = 10 * time.Minute
)

type artReq struct {
	s    *Service
	w    http.ResponseWriter
	r    *http.Request
	db   *sql.DB
	repo *artifactregistrypb.Repository
	n    repoName
	rest string // the path after the repository, with no leading slash
	base string // this repository's URL for the tool, with no trailing slash
	body []byte
}

type native struct {
	format artifactregistrypb.Repository_Format
	serve  func(*artReq)
}

var natives map[string]native

func init() {
	natives = map[string]native{
		"npm":    {artifactregistrypb.Repository_NPM, (*artReq).serveNPM},
		"maven":  {artifactregistrypb.Repository_MAVEN, (*artReq).serveMaven},
		"python": {artifactregistrypb.Repository_PYTHON, (*artReq).servePython},
		"go":     {artifactregistrypb.Repository_GO, (*artReq).serveGo},
		"apt":    {artifactregistrypb.Repository_APT, (*artReq).serveApt},
		"yum":    {artifactregistrypb.Repository_YUM, (*artReq).serveYum},
	}
}

// serveNative answers a request for one of the format prefixes, or says it
// isn't one (false).
func (s *Service) serveNative(w http.ResponseWriter, r *http.Request) bool {
	if s.serveFiles(w, r) {
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/upload/v1/") {
		s.serveUpload(w, r)
		return true
	}
	kind, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	nat, ok := natives[kind]
	if !ok {
		return false
	}
	var project, id string
	switch kind {
	case "apt":
		if remote, ok := strings.CutPrefix(rest, "remote/"); ok {
			p := strings.SplitN(remote, "/", 3)
			if len(p) != 3 {
				plain(w, http.StatusNotFound, "Not found")
				return true
			}
			project, id, rest = p[0], p[1], "upstream/"+p[2]
			break
		}
		// projects/PROJECT/dists/REPOSITORY/... or projects/PROJECT/pool/REPOSITORY/...
		p := strings.SplitN(rest, "/", 5)
		if len(p) < 4 || p[0] != "projects" || (p[2] != "dists" && p[2] != "pool") {
			plain(w, http.StatusNotFound, "Use projects/PROJECT/dists/REPOSITORY/..., as after LOCATION-apt.pkg.dev/ in Google Cloud.")
			return true
		}
		project, id = p[1], p[3]
		rest = p[2]
		if len(p) == 5 {
			rest += "/" + p[4]
		}
	case "yum":
		p := strings.SplitN(rest, "/", 4)
		if len(p) < 3 || p[0] != "projects" {
			plain(w, http.StatusNotFound, "Use projects/PROJECT/REPOSITORY/..., as after LOCATION-yum.pkg.dev/ in Google Cloud.")
			return true
		}
		project, id, rest = p[1], p[2], ""
		if len(p) == 4 {
			rest = p[3]
		}
	default:
		p := strings.SplitN(rest, "/", 3)
		if len(p) < 2 {
			plain(w, http.StatusNotFound, "Use PROJECT/REPOSITORY/..., as after LOCATION-"+kind+".pkg.dev/ in Google Cloud.")
			return true
		}
		project, id, rest = p[0], p[1], ""
		if len(p) == 3 {
			rest = p[2]
		}
	}
	var body []byte
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var err error
		if body, err = io.ReadAll(io.LimitReader(r.Body, maxUpload+1)); err != nil || len(body) > maxUpload {
			plain(w, http.StatusRequestEntityTooLarge, "The upload is larger than 512 MiB.")
			return true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, n, err := s.findRepo(project, id)
	if err != nil {
		plain(w, http.StatusNotFound, status.Convert(err).Message())
		return true
	}
	permission := downloadPermission
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		permission = uploadPermission
	}
	if !s.allowed(w, r, permission, n.String()) {
		return true
	}
	if repo.Format != nat.format {
		plain(w, http.StatusNotFound, fmt.Sprintf("Repository %s is a %s repository, not %s.", id, repo.Format, nat.format))
		return true
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	base := scheme + "://" + r.Host + "/" + kind
	switch kind {
	case "apt", "yum":
		base += "/projects/" + project
		if kind == "yum" {
			base += "/" + id
		}
	default:
		base += "/" + project + "/" + id
	}
	nat.serve(&artReq{s: s, w: w, r: r, db: db, repo: repo, n: n, rest: rest, base: base, body: body})
	return true
}

// findRepo finds the repository a native path names. In Google Cloud the
// location is in the host name; locally the repository is found by project
// and ID.
func (s *Service) findRepo(project, id string) (*sql.DB, *artifactregistrypb.Repository, repoName, error) {
	if gcplocal.ValidateProjectID(project) != nil || !repoIDPattern.MatchString(id) {
		return nil, nil, repoName{}, status.Errorf(3, "%s/%s isn't a repository: use PROJECT/REPOSITORY, as after LOCATION-FORMAT.pkg.dev/ in Google Cloud.", project, id)
	}
	db, err := s.db(project)
	if err != nil {
		return nil, nil, repoName{}, err
	}
	rows, err := db.Query(`SELECT spec FROM ar_repositories WHERE name LIKE ?`, "projects/"+project+"/locations/%/repositories/"+id)
	if err != nil {
		return nil, nil, repoName{}, err
	}
	defer rows.Close()
	var found []*artifactregistrypb.Repository
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		repo := &artifactregistrypb.Repository{}
		if protojsonUnmarshal(spec, repo) == nil {
			found = append(found, repo)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil, repoName{}, status.Errorf(5, "Repository %s isn't in project %s: create it first.", id, project)
	case 1:
	default:
		return nil, nil, repoName{}, status.Errorf(5, "Project %s has a repository %s in more than one location; gcp-local can't tell which one you mean.", project, id)
	}
	n, err := parseRepo(found[0].Name)
	return db, found[0], n, err
}

// ---- Responses ----

func plain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	io.WriteString(w, msg+"\n")
}

func (a *artReq) plain(code int, msg string) { plain(a.w, code, msg) }

func (a *artReq) json(code int, v any) {
	a.w.Header().Set("Content-Type", "application/json")
	a.w.WriteHeader(code)
	json.NewEncoder(a.w).Encode(v)
}

func (a *artReq) bytes(ctype string, b []byte) {
	a.w.Header().Set("Content-Type", ctype)
	a.w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	a.w.WriteHeader(http.StatusOK)
	if a.r.Method != http.MethodHead {
		a.w.Write(b)
	}
}

func (a *artReq) read() bool { return a.r.Method == http.MethodGet || a.r.Method == http.MethodHead }

// writable says whether the repository takes uploads, and answers 405 when
// it doesn't.
func (a *artReq) writable() bool {
	switch a.repo.Mode {
	case artifactregistrypb.Repository_REMOTE_REPOSITORY:
		a.plain(http.StatusMethodNotAllowed, "Repository "+a.n.ID+" is a remote repository: it holds what it fetched from its upstream, and takes no uploads.")
		return false
	case artifactregistrypb.Repository_VIRTUAL_REPOSITORY:
		a.plain(http.StatusMethodNotAllowed, "Repository "+a.n.ID+" is a virtual repository: upload to one of its upstream repositories.")
		return false
	}
	return true
}

// ---- Virtual and remote repositories ----

// leaves are the repositories a read consults: the repository itself, or for
// a virtual one its upstreams, highest priority first.
func (a *artReq) leaves() []*artReq {
	if a.repo.Mode != artifactregistrypb.Repository_VIRTUAL_REPOSITORY {
		return []*artReq{a}
	}
	policies := append([]*artifactregistrypb.UpstreamPolicy(nil), a.repo.GetVirtualRepositoryConfig().GetUpstreamPolicies()...)
	sort.SliceStable(policies, func(i, j int) bool {
		if policies[i].Priority != policies[j].Priority {
			return policies[i].Priority > policies[j].Priority
		}
		return policies[i].Id < policies[j].Id
	})
	var out []*artReq
	for _, p := range policies {
		n, err := parseRepo(p.Repository)
		if err != nil {
			continue
		}
		db, up, err := a.s.repoLocked(n.String())
		if err != nil || up.Format != a.repo.Format || up.Mode == artifactregistrypb.Repository_VIRTUAL_REPOSITORY {
			continue
		}
		leaf := *a
		leaf.db, leaf.repo, leaf.n = db, up, n
		out = append(out, &leaf)
	}
	return out
}

// upstreamBase is the URL a remote repository fetches from, with no
// trailing slash.
func upstreamBase(repo *artifactregistrypb.Repository) (string, error) {
	cfg := repo.GetRemoteRepositoryConfig()
	if cfg == nil {
		return "", fmt.Errorf("Repository %s has no remoteRepositoryConfig.", repo.Name)
	}
	var uri string
	switch {
	case cfg.GetCommonRepository().GetUri() != "":
		uri = cfg.GetCommonRepository().GetUri()
	case cfg.GetDockerRepository() != nil:
		uri = cfg.GetDockerRepository().GetCustomRepository().GetUri()
		if uri == "" && cfg.GetDockerRepository().GetPublicRepository() == artifactregistrypb.RemoteRepositoryConfig_DockerRepository_DOCKER_HUB {
			uri = "https://registry-1.docker.io"
		}
	case cfg.GetAptRepository() != nil:
		apt := cfg.GetAptRepository()
		uri = apt.GetCustomRepository().GetUri()
		if pub := apt.GetPublicRepository(); pub != nil {
			path := strings.Trim(pub.GetRepositoryPath(), "/")
			switch pub.GetRepositoryBase().String() {
			case "DEBIAN":
				uri = "http://deb.debian.org"
				if path == "" {
					path = "debian"
				}
			case "DEBIAN_SNAPSHOT":
				uri = "https://snapshot.debian.org"
			case "UBUNTU":
				uri = "http://archive.ubuntu.com"
				if path == "" {
					path = "ubuntu"
				}
			}
			if uri != "" {
				uri += "/" + path
			}
		}
	case cfg.GetNpmRepository() != nil:
		uri = cfg.GetNpmRepository().GetCustomRepository().GetUri()
		if uri == "" && cfg.GetNpmRepository().GetPublicRepository() == artifactregistrypb.RemoteRepositoryConfig_NpmRepository_NPMJS {
			uri = "https://registry.npmjs.org"
		}
	case cfg.GetMavenRepository() != nil:
		uri = cfg.GetMavenRepository().GetCustomRepository().GetUri()
		if uri == "" && cfg.GetMavenRepository().GetPublicRepository() == artifactregistrypb.RemoteRepositoryConfig_MavenRepository_MAVEN_CENTRAL {
			uri = "https://repo.maven.apache.org/maven2"
		}
	case cfg.GetPythonRepository() != nil:
		uri = cfg.GetPythonRepository().GetCustomRepository().GetUri()
		if uri == "" && cfg.GetPythonRepository().GetPublicRepository() == artifactregistrypb.RemoteRepositoryConfig_PythonRepository_PYPI {
			uri = "https://pypi.org"
		}
	case cfg.GetYumRepository() != nil:
		uri = cfg.GetYumRepository().GetCustomRepository().GetUri()
	}
	if uri == "" {
		return "", fmt.Errorf("Repository %s names an upstream gcp-local can't reach: use a custom repository URI.", repo.Name)
	}
	return strings.TrimRight(uri, "/"), nil
}

func (a *artReq) remote() bool {
	return a.repo.Mode == artifactregistrypb.Repository_REMOTE_REPOSITORY
}

var upstreamClient = &http.Client{
	Timeout: time.Minute,
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many upstream redirects")
		}
		if r.URL.Host != via[0].URL.Host || r.URL.Scheme != via[0].URL.Scheme {
			r.Header.Del("Authorization")
		}
		return nil
	},
}

// credentials is called outside the registry lock.
func (a *artReq) credentials() (string, string, error) {
	creds := a.repo.GetRemoteRepositoryConfig().GetUpstreamCredentials().GetUsernamePasswordCredentials()
	if creds == nil {
		return "", "", nil
	}
	if a.s.connections.Secret == nil {
		return "", "", fmt.Errorf("Secret Manager is unavailable")
	}
	password, err := a.s.connections.Secret(a.r.Context(), serviceAgent(a.n.Project), creds.GetPasswordSecretVersion())
	return creds.GetUsername(), string(password), err
}

// fetch asks a remote repository's upstream for rel (a path under its base
// URL). The registry's lock is released while it waits. status is 0 when
// the upstream couldn't be reached.
func (a *artReq) fetch(rel, accept string) (body []byte, ctype string, code int) {
	base, err := upstreamBase(a.repo)
	if err != nil {
		return nil, "", 0
	}
	a.s.mu.Unlock()
	defer a.s.mu.Lock()
	target := base + "/" + strings.TrimLeft(rel, "/")
	if strings.Contains(rel, "://") {
		target = rel // an absolute URL the upstream gave us
	}
	req, err := http.NewRequestWithContext(a.r.Context(), http.MethodGet, target, nil)
	if err != nil {
		return nil, "", 0
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	root, err := url.Parse(base)
	if err != nil {
		return nil, "", 0
	}
	if req.URL.Scheme == root.Scheme && req.URL.Host == root.Host {
		username, password, err := a.credentials()
		if err != nil {
			return nil, "", http.StatusForbidden
		}
		if username != "" {
			req.SetBasicAuth(username, password)
		}
	}
	resp, err := upstreamClient.Do(req)
	if err != nil {
		return nil, "", 0
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxUpload+1))
	if err != nil || len(body) > maxUpload {
		return nil, "", 0
	}
	return body, resp.Header.Get("Content-Type"), resp.StatusCode
}

// upstreamDoc returns an index document of a remote repository's upstream.
// It's cached for ttl on the service clock; when the upstream can't be
// reached, an older copy is better than none.
func (a *artReq) upstreamDoc(rel, accept string, ttl time.Duration) (body []byte, ctype string, ok bool) {
	var fetched string
	have := a.db.QueryRow(`SELECT content_type, body, fetched FROM ar_cache WHERE repo = ? AND key = ?`, a.repo.Name, rel).Scan(&ctype, &body, &fetched) == nil
	if have && a.s.now().Sub(ptime(fetched)) < ttl {
		return body, ctype, true
	}
	got, gotType, code := a.fetch(rel, accept)
	switch {
	case code == http.StatusOK && a.sameRepository():
		a.db.Exec(`INSERT INTO ar_cache (repo, key, content_type, body, fetched) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (repo, key) DO UPDATE SET content_type = excluded.content_type, body = excluded.body, fetched = excluded.fetched`,
			a.repo.Name, rel, gotType, got, tstr(a.s.now()))
		return got, gotType, true
	case code == 0 && have:
		return body, ctype, true
	}
	return nil, "", false
}

// cachedFile finds a file in a standard repository, or in a remote
// repository's cache, fetching it from the upstream (rel) and caching it
// when it isn't there yet.
func (a *artReq) cachedFile(pkg, version, name, rel string) (fileRow, bool) {
	if f, ok := loadFile(a.db, a.repo.Name, pkg, version, name); ok {
		return f, true
	}
	if !a.remote() || rel == "" {
		return fileRow{}, false
	}
	body, _, code := a.fetch(rel, "")
	if code != http.StatusOK || !a.sameRepository() {
		return fileRow{}, false
	}
	if _, err := a.s.putFileLocked(a.db, a.repo.Name, pkg, version, name, body, true); err != nil {
		return fileRow{}, false
	}
	return loadFile(a.db, a.repo.Name, pkg, version, name)
}

// ---- Uploads ----

// uploadParts reads an upload the way Google's upload endpoints and tools
// send it: a plain body, or multipart whose first JSON part is metadata and
// whose last part is the file. Fields the tool sent as form values or query
// parameters are in meta too.
func uploadParts(r *http.Request, body []byte) (meta map[string]string, data []byte, filename string, err error) {
	meta = map[string]string{}
	for k, v := range r.URL.Query() {
		meta[k] = v[0]
	}
	ctype, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if !strings.HasPrefix(ctype, "multipart/") {
		return meta, body, "", nil
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return meta, data, filename, nil
		}
		if err != nil {
			return nil, nil, "", err
		}
		b, err := io.ReadAll(part)
		if err != nil {
			return nil, nil, "", err
		}
		partType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		switch {
		case part.FileName() != "":
			data, filename = b, part.FileName()
		case partType == "application/json":
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				for k, v := range m {
					switch v := v.(type) {
					case string:
						meta[k] = v
					case []any:
						if k == "tags" {
							var tags []string
							for _, value := range v {
								tag, ok := value.(string)
								if !ok {
									return nil, nil, "", fmt.Errorf("tags must be strings")
								}
								tags = append(tags, tag)
							}
							meta[k] = strings.Join(tags, ",")
						}
					}
				}
			}
			if data == nil {
				data = b
			}
		case part.FormName() != "":
			meta[part.FormName()] = string(b)
		default:
			data = b
		}
	}
}

var uploadPath = regexp.MustCompile(`^/upload/v1/(projects/[^/]+/locations/[^/]+/repositories/[^/]+)/(aptArtifacts|yumArtifacts|goModules|genericArtifacts|kfpArtifacts):create$`)

// serveUpload takes the media uploads Artifact Registry's REST API has for
// apt and yum packages and Go modules, and answers with a finished
// operation, as Google does.
func (s *Service) serveUpload(w http.ResponseWriter, r *http.Request) {
	m := uploadPath.FindStringSubmatch(r.URL.Path)
	if m == nil || r.Method != http.MethodPost {
		plain(w, http.StatusNotFound, "Unknown Artifact Registry media upload.")
		return
	}
	n, err := parseRepo(m[1])
	if err != nil {
		plain(w, http.StatusBadRequest, status.Convert(err).Message())
		return
	}
	if !s.allowed(w, r, uploadPermission, n.String()) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxUpload+1))
	if err != nil || len(body) > maxUpload {
		plain(w, http.StatusRequestEntityTooLarge, "The upload is larger than 512 MiB.")
		return
	}
	meta, data, filename, err := uploadParts(r, body)
	if err != nil {
		plain(w, http.StatusBadRequest, "The upload isn't valid multipart: "+err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(n.String())
	if err != nil {
		plain(w, http.StatusNotFound, status.Convert(err).Message())
		return
	}
	want := map[string]artifactregistrypb.Repository_Format{"aptArtifacts": artifactregistrypb.Repository_APT,
		"yumArtifacts": artifactregistrypb.Repository_YUM, "goModules": artifactregistrypb.Repository_GO,
		"genericArtifacts": artifactregistrypb.Repository_GENERIC, "kfpArtifacts": artifactregistrypb.Repository_KFP}[m[2]]
	if repo.Format != want {
		plain(w, http.StatusBadRequest, fmt.Sprintf("Repository %s is a %s repository: %s go in %s repositories.", n.ID, repo.Format, m[2], want))
		return
	}
	if repo.Mode != artifactregistrypb.Repository_STANDARD_REPOSITORY {
		plain(w, http.StatusBadRequest, "Repository "+n.ID+" isn't a standard repository: upload to a standard one.")
		return
	}
	var res proto.Message
	switch want {
	case artifactregistrypb.Repository_APT:
		res, err = s.uploadApt(db, repo, n, data, filename)
	case artifactregistrypb.Repository_YUM:
		res, err = s.uploadYum(db, repo, n, data, filename)
	case artifactregistrypb.Repository_GENERIC:
		res, err = s.uploadGeneric(db, n, data, meta, filename)
	case artifactregistrypb.Repository_KFP:
		var version string
		_, version, err = s.uploadKFP(db, n, data, meta)
		res = &artifactregistrypb.KfpArtifact{Name: n.String() + "/kfpArtifacts/" + version, Version: version}
	default:
		res, err = s.uploadGo(db, repo, n, data, meta)
	}
	if err != nil {
		code := http.StatusBadRequest
		if status.Code(err) == 6 {
			code = http.StatusConflict
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": status.Convert(err).Message()}})
		return
	}
	op, err := s.operationLocked(db, n.Project, n.Location, res)
	if err != nil {
		plain(w, http.StatusInternalServerError, err.Error())
		return
	}
	out, err := protojson.Marshal(op)
	if err != nil {
		plain(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if want == artifactregistrypb.Repository_GENERIC || want == artifactregistrypb.Repository_KFP {
		json.NewEncoder(w).Encode(map[string]json.RawMessage{"operation": out})
		return
	}
	w.Write(out)
}

// escapeURLPath escapes a path's segments but keeps its slashes.
func escapeURLPath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (a *artReq) sameRepository() bool {
	_, repo, err := a.s.repoLocked(a.repo.Name)
	return err == nil && repo.GetCreateTime().AsTime().Equal(a.repo.GetCreateTime().AsTime())
}

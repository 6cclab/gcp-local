package gateway

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/hosting"
)

const hostingSitePrefix = "hosting/sites/"

var hostingID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var hostingHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

type hostingSite struct {
	Name       string            `json:"name"`
	DefaultURL string            `json:"defaultUrl"`
	AppID      string            `json:"appId,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Type       string            `json:"type,omitempty"`
}

type hostingVersion struct {
	Name   string            `json:"name"`
	Status string            `json:"status"`
	Config json.RawMessage   `json:"config,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

type hostingRelease struct {
	Name        string         `json:"name"`
	Version     hostingVersion `json:"version"`
	Type        string         `json:"type"`
	Message     string         `json:"message,omitempty"`
	ReleaseTime time.Time      `json:"releaseTime"`
}

type hostingChannel struct {
	Name       string          `json:"name"`
	URL        string          `json:"url"`
	TTL        string          `json:"ttl,omitempty"`
	Release    *hostingRelease `json:"release,omitempty"`
	ExpireTime *time.Time      `json:"expireTime,omitempty"`
}

func hostingURL(host, site, channel string) string {
	authority := site
	if channel != "live" {
		authority += "--" + channel
	}
	authority += hostingDomain
	if _, port, err := net.SplitHostPort(host); err == nil {
		authority = net.JoinHostPort(authority, port)
	}
	return "http://" + authority
}

func hostingRead[T any](db *sql.DB, key string) (T, error) {
	var result T
	body, err := firebaseGet(db, key)
	if err == nil {
		err = json.Unmarshal(body, &result)
	}
	return result, err
}

// HostingRewrite sends an invocation to a local Functions or Cloud Run service.
type HostingRewrite func(http.ResponseWriter, *http.Request, string, hosting.Rewrite)

type firebaseHosting struct {
	g       *Gateway
	mu      sync.Mutex
	now     func() time.Time
	newID   func() string
	rewrite HostingRewrite
}

func (g *Gateway) MountFirebaseHosting(now func() time.Time, rewrite HostingRewrite) {
	if now == nil {
		now = g.now
	}
	h := &firebaseHosting{g: g, now: now, newID: func() string { return strings.ToLower(rand.Text()) }, rewrite: rewrite}
	g.hosting = h
	g.Mount("firebasehosting", http.HandlerFunc(h.api))
}

func (h *firebaseHosting) siteProject(site string) (string, bool) {
	projects, err := gcplocal.ListProjects(h.g.stateDir)
	if err != nil {
		return "", false
	}
	for _, project := range projects {
		db, err := h.g.firebaseDB(project)
		if err != nil {
			continue
		}
		if _, err := firebaseGet(db, hostingSitePrefix+site); err == nil {
			return project, true
		}
	}
	return "", false
}

func (h *firebaseHosting) api(w http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(p) > 0 && p[0] == "upload" {
		h.upload(w, r, p)
		return
	}
	if len(p) < 3 || p[0] != "v1beta1" {
		http.NotFound(w, r)
		return
	}
	var project, site string
	var tail []string
	switch {
	case len(p) >= 4 && p[1] == "projects" && p[3] == "sites":
		var ok bool
		project, ok = h.g.firebaseProject(w, p[2])
		if !ok {
			return
		}
		if len(p) == 4 {
			h.sites(w, r, project)
			return
		}
		site, tail = p[4], p[5:]
	case p[1] == "sites":
		site, tail = p[2], p[3:]
		var ok bool
		project, ok = h.siteProject(site)
		if !ok {
			firebaseResult(w, nil, sql.ErrNoRows)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	if !hostingID.MatchString(site) {
		http.NotFound(w, r)
		return
	}
	key := hostingSitePrefix + site
	permission := "firebasehosting.sites.update"
	if r.Method == http.MethodGet {
		permission = "firebasehosting.sites.get"
	} else if r.Method == http.MethodDelete && len(tail) == 0 {
		permission = "firebasehosting.sites.delete"
	}
	if !h.g.firebaseAllowed(w, r, project, permission) {
		return
	}
	db, err := h.g.firebaseDB(project)
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	value, err := hostingRead[hostingSite](db, key)
	if errors.Is(err, sql.ErrNoRows) && site == project {
		value = hostingSite{Name: "projects/" + project + "/sites/" + site, DefaultURL: hostingURL(r.Host, site, "live"), Type: "DEFAULT_SITE"}
		err = firebaseSet(db, key, value)
	}
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	if len(tail) == 0 {
		h.site(w, r, db, project, site, key, value)
		return
	}

	switch tail[0] {
	case "versions":
		h.versions(w, r, db, project, site, tail[1:])
	case "channels":
		h.channels(w, r, db, site, tail[1:])
	case "releases":
		h.releases(w, r, db, site, "live", tail[1:])
	default:
		http.NotFound(w, r)
	}
}

func (h *firebaseHosting) site(w http.ResponseWriter, r *http.Request, db *sql.DB, project, site, key string, value hostingSite) {
	value.DefaultURL = hostingURL(r.Host, site, "live")
	switch r.Method {
	case http.MethodGet:
		firebaseResult(w, value, nil)
	case http.MethodPatch:
		var patch hostingSite
		if !firebaseBody(w, r, &patch) {
			return
		}
		mask := r.URL.Query().Get("updateMask")
		if mask == "" || strings.Contains(mask, "appId") {
			value.AppID = patch.AppID
		}
		if mask == "" || strings.Contains(mask, "labels") {
			value.Labels = patch.Labels
		}
		firebaseResult(w, value, firebaseSet(db, key, value))
	case http.MethodDelete:
		if project == site {
			writeError(w, 400, "FAILED_PRECONDITION", "The default Hosting site cannot be deleted.")
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		tx, err := db.Begin()
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		defer tx.Rollback()
		_, err = tx.Exec("DELETE FROM firebase_resources WHERE name=? OR instr(name,?)=1", key, key+"/")
		if err == nil {
			_, err = tx.Exec(`DELETE FROM firebase_hosting_blobs WHERE hash NOT IN
				(SELECT json_extract(CAST(body AS TEXT),'$') FROM firebase_resources WHERE name LIKE 'hosting/sites/%/versions/%/files/%')`)
		}
		if err == nil {
			err = tx.Commit()
		}
		firebaseResult(w, struct{}{}, err)
	default:
		http.NotFound(w, r)
	}
}

func (h *firebaseHosting) sites(w http.ResponseWriter, r *http.Request, project string) {
	if !h.g.firebaseAllowed(w, r, project, "firebasehosting.sites."+firebaseVerb(r, true)) {
		return
	}
	db, err := h.g.firebaseDB(project)
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, err := firebaseList(db, hostingSitePrefix, true)
		if err == nil {
			if _, err = firebaseGet(db, hostingSitePrefix+project); errors.Is(err, sql.ErrNoRows) {
				site := hostingSite{Name: "projects/" + project + "/sites/" + project, DefaultURL: hostingURL(r.Host, project, "live"), Type: "DEFAULT_SITE"}
				var data []byte
				data, err = json.Marshal(site)
				items = append(items, data)
			}
		}
		firebaseResult(w, map[string]any{"sites": items}, err)
	case http.MethodPost:
		id := r.URL.Query().Get("siteId")
		if !hostingID.MatchString(id) {
			writeError(w, 400, "INVALID_ARGUMENT", "Invalid Hosting site ID.")
			return
		}
		var site hostingSite
		if !firebaseBody(w, r, &site) {
			return
		}
		site.Name = "projects/" + project + "/sites/" + id
		site.DefaultURL = hostingURL(r.Host, id, "live")
		site.Type = "USER_SITE"
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, exists := h.siteProject(id); exists || id == project {
			writeError(w, 409, "ALREADY_EXISTS", "Hosting site already exists.")
			return
		}
		if r.URL.Query().Get("validateOnly") != "true" {
			err = firebaseSet(db, hostingSitePrefix+id, site)
		}
		firebaseResult(w, site, err)
	default:
		http.NotFound(w, r)
	}
}

func (h *firebaseHosting) versions(w http.ResponseWriter, r *http.Request, db *sql.DB, project, site string, p []string) {
	prefix := hostingSitePrefix + site + "/versions/"
	if len(p) == 0 {
		switch r.Method {
		case http.MethodGet:
			items, err := firebaseList(db, prefix, true)
			firebaseResult(w, map[string]any{"versions": items}, err)
		case http.MethodPost:
			var version hostingVersion
			if !firebaseBody(w, r, &version) {
				return
			}
			id := h.newID()
			version.Name = "sites/" + site + "/versions/" + id
			version.Status = "CREATED"
			firebaseResult(w, version, firebaseSet(db, prefix+id, version))
		default:
			http.NotFound(w, r)
		}
		return
	}
	if len(p) != 1 {
		http.NotFound(w, r)
		return
	}
	id, populate := strings.CutSuffix(p[0], ":populateFiles")
	key := prefix + id
	h.mu.Lock()
	defer h.mu.Unlock()
	v, err := hostingRead[hostingVersion](db, key)
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	switch {
	case r.Method == http.MethodGet && !populate:
		firebaseResult(w, v, nil)
	case r.Method == http.MethodPost && populate:
		if v.Status != "CREATED" {
			writeError(w, 400, "FAILED_PRECONDITION", "Version is already finalized.")
			return
		}
		h.populate(w, r, db, project, site, id, key)
	case r.Method == http.MethodPatch && !populate:
		var update hostingVersion
		if !firebaseBody(w, r, &update) {
			return
		}
		if v.Status != "CREATED" {
			writeError(w, 400, "FAILED_PRECONDITION", "Version is already finalized.")
			return
		}
		if update.Status == "FINALIZED" {
			var missing bool
			err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM firebase_resources f WHERE instr(f.name,?)=1 AND NOT EXISTS
				(SELECT 1 FROM firebase_hosting_blobs b WHERE b.hash=json_extract(CAST(f.body AS TEXT),'$')))`, key+"/files/").Scan(&missing)
			if err != nil {
				firebaseResult(w, nil, err)
				return
			}
			if missing {
				writeError(w, 400, "FAILED_PRECONDITION", "Upload all files before finalizing the version.")
				return
			}
			v.Status = "FINALIZED"
		} else if update.Status != "" && update.Status != "CREATED" {
			writeError(w, 400, "INVALID_ARGUMENT", "Invalid version status.")
			return
		}
		if update.Config != nil {
			v.Config = update.Config
		}
		if update.Labels != nil {
			v.Labels = update.Labels
		}
		firebaseResult(w, v, firebaseSet(db, key, v))
	default:
		http.NotFound(w, r)
	}
}

func (h *firebaseHosting) populate(w http.ResponseWriter, r *http.Request, db *sql.DB, project, site, id, key string) {
	var request struct{ Files map[string]string }
	if !firebaseBody(w, r, &request) {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	defer tx.Rollback()
	required := map[string]bool{}
	for name, hash := range request.Files {
		if !strings.HasPrefix(name, "/") || path.Clean(name) != name || name == "/" || !hostingHash.MatchString(hash) {
			writeError(w, 400, "INVALID_ARGUMENT", "Invalid Hosting file path or hash.")
			return
		}
		body, _ := json.Marshal(hash)
		_, err = tx.Exec(`INSERT INTO firebase_resources(name,body) VALUES (?,?) ON CONFLICT(name) DO UPDATE SET body=excluded.body`, key+"/files"+name, body)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		var exists bool
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM firebase_hosting_blobs WHERE hash=?)", hash).Scan(&exists)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		required[hash] = !exists
	}
	hashes := []string{}
	for hash, needed := range required {
		if needed {
			hashes = append(hashes, hash)
		}
	}
	sort.Strings(hashes)
	firebaseResult(w, map[string]any{
		"uploadUrl":            "http://" + r.Host + "/firebasehosting/upload/" + project + "/" + site + "/" + id,
		"uploadRequiredHashes": hashes,
	}, tx.Commit())
}

func (h *firebaseHosting) upload(w http.ResponseWriter, r *http.Request, p []string) {
	if len(p) != 5 || r.Method != http.MethodPost || !hostingHash.MatchString(p[4]) {
		http.NotFound(w, r)
		return
	}
	project, ok := h.g.firebaseProject(w, p[1])
	if !ok || !h.g.firebaseAllowed(w, r, project, "firebasehosting.sites.update") {
		return
	}
	db, err := h.g.firebaseDB(project)
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	key := hostingSitePrefix + p[2] + "/versions/" + p[3]
	var needed bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM firebase_resources WHERE instr(name,?)=1 AND json_extract(CAST(body AS TEXT),'$')=?)`, key+"/files/", p[4]).Scan(&needed)
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	if !needed {
		firebaseResult(w, nil, sql.ErrNoRows)
		return
	}
	const maxFile = 256 << 20
	compressed, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFile))
	if err != nil {
		writeError(w, 413, "INVALID_ARGUMENT", "Hosting upload is too large.")
		return
	}
	digest := sha256.Sum256(compressed)
	if hex.EncodeToString(digest[:]) != p[4] {
		writeError(w, 400, "INVALID_ARGUMENT", "The upload does not match the requested content hash.")
		return
	}
	zipped, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		writeError(w, 400, "INVALID_ARGUMENT", "Hosting uploads must be gzip files.")
		return
	}
	defer zipped.Close()
	body, err := io.ReadAll(io.LimitReader(zipped, maxFile+1))
	if err != nil || len(body) > maxFile {
		writeError(w, 400, "INVALID_ARGUMENT", "Invalid or oversized gzip file.")
		return
	}
	_, err = db.Exec(`INSERT OR IGNORE INTO firebase_hosting_blobs(hash,body)
		SELECT ?,? WHERE EXISTS (SELECT 1 FROM firebase_resources WHERE instr(name,?)=1 AND json_extract(CAST(body AS TEXT),'$')=?)`,
		p[4], body, key+"/files/", p[4])
	firebaseResult(w, struct{}{}, err)
}

func (h *firebaseHosting) channels(w http.ResponseWriter, r *http.Request, db *sql.DB, site string, p []string) {
	prefix := hostingSitePrefix + site + "/channels/"
	if len(p) >= 2 && p[1] == "releases" {
		h.releases(w, r, db, site, p[0], p[2:])
		return
	}
	switch {
	case len(p) == 0 && r.Method == http.MethodGet:
		items, err := firebaseList(db, prefix, true)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		channels := []hostingChannel{}
		live := false
		for _, item := range items {
			var channel hostingChannel
			if err := json.Unmarshal(item, &channel); err != nil {
				firebaseResult(w, nil, err)
				return
			}
			if channel.ExpireTime != nil && !h.now().Before(*channel.ExpireTime) {
				continue
			}
			id := path.Base(channel.Name)
			live = live || id == "live"
			channel.URL = hostingURL(r.Host, site, id)
			channels = append(channels, channel)
		}
		if !live {
			channels = append(channels, newHostingChannel(r.Host, site, "live"))
		}
		firebaseResult(w, map[string]any{"channels": channels}, nil)
	case len(p) == 0 && r.Method == http.MethodPost:
		id := r.URL.Query().Get("channelId")
		if !hostingID.MatchString(id) || id == "live" {
			writeError(w, 400, "INVALID_ARGUMENT", "Invalid channel ID.")
			return
		}
		channel := newHostingChannel(r.Host, site, id)
		if !firebaseBody(w, r, &channel) {
			return
		}
		channel = newHostingChannel(r.Host, site, id).withTTL(channel.TTL, h.now())
		if channel.ExpireTime == nil {
			writeError(w, 400, "INVALID_ARGUMENT", "Channel TTL must be a positive duration in seconds.")
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, err := h.readChannel(db, r.Host, site, id); err == nil {
			writeError(w, 409, "ALREADY_EXISTS", "Channel already exists.")
			return
		} else if !errors.Is(err, sql.ErrNoRows) {
			firebaseResult(w, nil, err)
			return
		}
		tx, err := db.Begin()
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		defer tx.Rollback()
		key := prefix + id
		if _, err := tx.Exec("DELETE FROM firebase_resources WHERE instr(name,?)=1", key+"/"); err != nil {
			firebaseResult(w, nil, err)
			return
		}
		body, _ := json.Marshal(channel)
		_, err = tx.Exec(`INSERT INTO firebase_resources(name,body) VALUES (?,?) ON CONFLICT(name) DO UPDATE SET body=excluded.body`, key, body)
		if err == nil {
			err = tx.Commit()
		}
		firebaseResult(w, channel, err)
	case len(p) == 1 && r.Method == http.MethodGet:
		channel, err := h.readChannel(db, r.Host, site, p[0])
		firebaseResult(w, channel, err)
	case len(p) == 1 && r.Method == http.MethodPatch && p[0] != "live":
		h.mu.Lock()
		defer h.mu.Unlock()
		channel, err := h.readChannel(db, r.Host, site, p[0])
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		var patch struct{ TTL string }
		if !firebaseBody(w, r, &patch) {
			return
		}
		channel = channel.withTTL(patch.TTL, h.now())
		if channel.ExpireTime == nil {
			writeError(w, 400, "INVALID_ARGUMENT", "Channel TTL must be a positive duration in seconds.")
			return
		}
		firebaseResult(w, channel, firebaseSet(db, prefix+p[0], channel))
	case len(p) == 1 && r.Method == http.MethodDelete && p[0] != "live":
		h.mu.Lock()
		defer h.mu.Unlock()
		key := prefix + p[0]
		res, err := db.Exec("DELETE FROM firebase_resources WHERE name=? OR instr(name,?)=1", key, key+"/")
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				err = sql.ErrNoRows
			}
		}
		firebaseResult(w, struct{}{}, err)
	default:
		http.NotFound(w, r)
	}
}

func newHostingChannel(host, site, id string) hostingChannel {
	return hostingChannel{Name: "sites/" + site + "/channels/" + id, URL: hostingURL(host, site, id)}
}

// Preview channels expire on the gateway clock.
func (c hostingChannel) withTTL(ttl string, now time.Time) hostingChannel {
	if ttl == "" {
		ttl = "604800s"
	}
	c.TTL = ttl
	c.ExpireTime = nil
	duration, err := time.ParseDuration(ttl)
	if err == nil && strings.HasSuffix(ttl, "s") && duration > 0 {
		expiry := now.Add(duration).UTC()
		c.ExpireTime = &expiry
	}
	return c
}

func (h *firebaseHosting) readChannel(db *sql.DB, host, site, id string) (hostingChannel, error) {
	channel, err := hostingRead[hostingChannel](db, hostingSitePrefix+site+"/channels/"+id)
	if id == "live" && errors.Is(err, sql.ErrNoRows) {
		return newHostingChannel(host, site, id), nil
	}
	channel.URL = hostingURL(host, site, id)
	if channel.ExpireTime != nil && !h.now().Before(*channel.ExpireTime) {
		return hostingChannel{}, sql.ErrNoRows
	}
	return channel, err
}

func (h *firebaseHosting) releases(w http.ResponseWriter, r *http.Request, db *sql.DB, site, channelID string, p []string) {
	key := hostingSitePrefix + site + "/channels/" + channelID
	switch {
	case len(p) == 0 && r.Method == http.MethodGet:
		items, err := firebaseList(db, key+"/releases/", true)
		firebaseResult(w, map[string]any{"releases": items}, err)
	case len(p) == 1 && r.Method == http.MethodGet:
		item, err := firebaseGet(db, key+"/releases/"+p[0])
		firebaseResult(w, item, err)
	case len(p) == 0 && r.Method == http.MethodPost:
		h.mu.Lock()
		defer h.mu.Unlock()
		channel, err := h.readChannel(db, r.Host, site, channelID)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		var request struct{ Message, Type string }
		if !firebaseBody(w, r, &request) {
			return
		}
		name := r.URL.Query().Get("versionName")
		id, ok := strings.CutPrefix(name, "sites/"+site+"/versions/")
		if !ok || id == "" || strings.Contains(id, "/") {
			writeError(w, 400, "INVALID_ARGUMENT", "Invalid release version.")
			return
		}
		v, err := hostingRead[hostingVersion](db, hostingSitePrefix+site+"/versions/"+id)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		if v.Status != "FINALIZED" {
			writeError(w, 400, "FAILED_PRECONDITION", "The release needs a finalized version.")
			return
		}
		if request.Type == "" {
			request.Type = "DEPLOY"
		}
		releaseID := h.newID()
		release := hostingRelease{Name: channel.Name + "/releases/" + releaseID, Version: v, Type: request.Type, Message: request.Message, ReleaseTime: h.now().UTC()}
		channel.Release = &release
		tx, err := db.Begin()
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		defer tx.Rollback()
		releaseBody, _ := json.Marshal(release)
		channelBody, _ := json.Marshal(channel)
		_, err = tx.Exec(`INSERT INTO firebase_resources(name,body) VALUES (?,?),(?,?) ON CONFLICT(name) DO UPDATE SET body=excluded.body`, key+"/releases/"+releaseID, releaseBody, key, channelBody)
		if err == nil {
			err = tx.Commit()
		}
		firebaseResult(w, release, err)
	default:
		http.NotFound(w, r)
	}
}

const hostingDomain = ".web.app.localhost"

func hostingTarget(host string) (string, bool) {
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	return strings.CutSuffix(host, hostingDomain)
}

// WithHosting routes site hosts before the gateway's console and operator UI.
func (g *Gateway) WithHosting(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := hostingTarget(r.Host); g.hosting != nil && ok {
			g.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *firebaseHosting) serve(w http.ResponseWriter, r *http.Request) bool {
	target, ok := hostingTarget(r.Host)
	if !ok {
		return false
	}

	site, channel := target, "live"
	project, found := h.siteProject(site)
	if !found {
		if base, preview, ok := strings.Cut(target, "--"); ok {
			site, channel = base, preview
			project, found = h.siteProject(site)
		}
	}
	if !found {
		http.NotFound(w, r)
		return true
	}
	db, err := h.g.firebaseDB(project)
	if err != nil {
		http.Error(w, "Could not open Hosting site.", 500)
		return true
	}
	active, err := h.readChannel(db, r.Host, site, channel)
	if err != nil || active.Release == nil {
		http.NotFound(w, r)
		return true
	}
	version := active.Release.Version
	var config hosting.Config
	if len(version.Config) > 0 && json.Unmarshal(version.Config, &config) != nil {
		http.Error(w, "Invalid Hosting configuration.", 500)
		return true
	}
	for name, values := range config.HeadersFor(r.URL.Path) {
		w.Header()[name] = values
	}
	if location, code := config.RedirectFor(r.URL.Path); code != 0 {
		http.Redirect(w, r, location, code)
		return true
	}
	prefix := "hosting/" + version.Name + "/files"
	var files map[string]string
	var manifest string
	err = db.QueryRow(`SELECT json_group_object(substr(name,?),json_extract(CAST(body AS TEXT),'$')) FROM firebase_resources WHERE instr(name,?)=1`, len(prefix)+1, prefix+"/").Scan(&manifest)
	if err != nil || json.Unmarshal([]byte(manifest), &files) != nil {
		http.Error(w, "Could not read Hosting files.", 500)
		return true
	}
	file, location := config.ResolveFile(r.URL.Path, files)
	if location != "" {
		if r.URL.RawQuery != "" {
			location += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, location, 301)
		return true
	}
	if file == "" {
		if rule, ok := config.RewriteFor(r.URL.Path); ok {
			if rule.Path != "" {
				file = "/" + strings.TrimPrefix(rule.Path, "/")
			} else if h.rewrite != nil {
				req := r.Clone(r.Context())
				req.Header.Del("Cookie")
				if session, err := r.Cookie("__session"); err == nil {
					req.AddCookie(session)
				}
				h.rewrite(w, req, project, rule)
				return true
			}
		}
	}
	if file != "" && h.file(w, r, db, file, files[file], active.Release.ReleaseTime, http.StatusOK) {
		return true
	}
	if files["/404.html"] != "" {
		for name, values := range config.HeadersFor("/404.html") {
			w.Header()[name] = values
		}
	}
	if !h.file(w, r, db, "/404.html", files["/404.html"], time.Time{}, http.StatusNotFound) {
		http.NotFound(w, r)
	}
	return true
}

func (h *firebaseHosting) file(w http.ResponseWriter, r *http.Request, db *sql.DB, file, hash string, modified time.Time, code int) bool {
	if hash == "" {
		return false
	}
	var body []byte
	if err := db.QueryRow("SELECT body FROM firebase_hosting_blobs WHERE hash=?", hash).Scan(&body); err != nil {
		return false
	}
	if w.Header().Get("Content-Type") == "" {
		contentType := mime.TypeByExtension(path.Ext(file))
		if contentType == "" {
			contentType = http.DetectContentType(body)
		}
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("ETag", `"`+hash+`"`)
	if code == http.StatusOK {
		http.ServeContent(w, r, path.Base(file), modified, bytes.NewReader(body))
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(code)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}
	return true
}

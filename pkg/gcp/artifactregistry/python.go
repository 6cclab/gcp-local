package artifactregistry

// Python: the simple index (PEP 503, and PEP 691's JSON form when the client
// asks for it) and twine's legacy upload API (a multipart POST to the
// repository URL). A package is the normalized project name, a version is
// the release, and its files are the sdist and wheels.

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

var (
	pyNormalizer = regexp.MustCompile(`[-_.]+`)
	pyAnchor     = regexp.MustCompile(`(?is)<a\s([^>]*)>([^<]*)</a>`)
	pyAttr       = regexp.MustCompile(`(?is)([a-z-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

func pyNormalize(name string) string {
	return strings.ToLower(pyNormalizer.ReplaceAllString(name, "-"))
}

// pyVersion reads the version out of a distribution's file name:
// name-1.0.tar.gz, name-1.0-py3-none-any.whl.
func pyVersion(file string) string {
	base := file
	for _, ext := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".zip", ".tgz", ".egg"} {
		base = strings.TrimSuffix(base, ext)
	}
	if strings.HasSuffix(base, ".whl") {
		parts := strings.Split(strings.TrimSuffix(base, ".whl"), "-")
		if len(parts) >= 2 {
			return parts[1]
		}
	}
	if i := strings.LastIndex(base, "-"); i >= 0 {
		return base[i+1:]
	}
	return base
}

type pyFile struct {
	Name, SHA256, RequiresPython string
}

func (a *artReq) servePython() {
	rest := strings.Trim(a.rest, "/")
	switch {
	case a.r.Method == http.MethodPost && rest == "":
		a.pyUpload()
	case !a.read():
		a.plain(405, "Method not allowed")
	case rest == "simple" || rest == "":
		a.pyIndex()
	case strings.HasPrefix(rest, "simple/"):
		a.pyPackagePage(pyNormalize(strings.Trim(strings.TrimPrefix(rest, "simple/"), "/")))
	case strings.HasPrefix(rest, "packages/"):
		pkg, file, ok := strings.Cut(strings.TrimPrefix(rest, "packages/"), "/")
		if !ok {
			a.plain(404, "Not found")
			return
		}
		a.pyFileGet(pkg, file)
	default:
		a.plain(404, "Not found")
	}
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/vnd.pypi.simple.v1+json")
}

func (a *artReq) pyIndex() {
	seen := map[string]bool{}
	for _, leaf := range a.leaves() {
		if leaf.remote() {
			continue // an upstream's whole index is too big to proxy; pip asks for projects by name
		}
		rows, _ := listPackageRows(leaf.db, leaf.repo.Name)
		for _, p := range rows {
			seen[p.Name] = true
		}
	}
	var names []string
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	if wantsJSON(a.r) {
		type project struct {
			Name string `json:"name"`
		}
		projects := []project{}
		for _, n := range names {
			projects = append(projects, project{n})
		}
		a.w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
		a.w.WriteHeader(200)
		json.NewEncoder(a.w).Encode(map[string]any{"meta": map[string]string{"api-version": "1.0"}, "projects": projects})
		return
	}
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html><head><meta name=\"pypi:repository-version\" content=\"1.0\"><title>Simple index</title></head><body>\n")
	for _, n := range names {
		fmt.Fprintf(&b, "<a href=\"%s/\">%s</a><br/>\n", html.EscapeString(url.PathEscape(n)), html.EscapeString(n))
	}
	b.WriteString("</body></html>\n")
	a.bytes("text/html; charset=utf-8", []byte(b.String()))
}

func (a *artReq) pyPackagePage(pkg string) {
	seen := map[string]bool{}
	var files []pyFile
	for _, leaf := range a.leaves() {
		fs, ok := leaf.pyFiles(pkg)
		if !ok {
			continue
		}
		for _, f := range fs {
			if !seen[f.Name] {
				seen[f.Name] = true
				files = append(files, f)
			}
		}
	}
	if len(files) == 0 {
		a.plain(404, "No package "+pkg+" in repository "+a.n.ID+".")
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	link := func(f pyFile) string { return a.base + "/packages/" + pkg + "/" + url.PathEscape(f.Name) }
	if wantsJSON(a.r) {
		type jf struct {
			Filename       string            `json:"filename"`
			URL            string            `json:"url"`
			Hashes         map[string]string `json:"hashes"`
			RequiresPython string            `json:"requires-python,omitempty"`
		}
		out := []jf{}
		for _, f := range files {
			h := map[string]string{}
			if f.SHA256 != "" {
				h["sha256"] = f.SHA256
			}
			out = append(out, jf{f.Name, link(f), h, f.RequiresPython})
		}
		a.w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
		a.w.WriteHeader(200)
		json.NewEncoder(a.w).Encode(map[string]any{"meta": map[string]string{"api-version": "1.0"}, "name": pkg, "files": out})
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<!DOCTYPE html>\n<html><head><meta name=\"pypi:repository-version\" content=\"1.0\"><title>Links for %s</title></head><body>\n<h1>Links for %s</h1>\n", html.EscapeString(pkg), html.EscapeString(pkg))
	for _, f := range files {
		href := link(f)
		if f.SHA256 != "" {
			href += "#sha256=" + f.SHA256
		}
		attr := ""
		if f.RequiresPython != "" {
			attr = ` data-requires-python="` + html.EscapeString(f.RequiresPython) + `"`
		}
		fmt.Fprintf(&b, "<a href=\"%s\"%s>%s</a><br/>\n", html.EscapeString(href), attr, html.EscapeString(f.Name))
	}
	b.WriteString("</body></html>\n")
	a.bytes("text/html; charset=utf-8", []byte(b.String()))
}

// pyFiles lists the files of a project in one repository: what it stores,
// or what the upstream's page for the project links to.
func (a *artReq) pyFiles(pkg string) ([]pyFile, bool) {
	if a.remote() {
		return a.pyRemoteFiles(pkg)
	}
	rows, err := listFiles(a.db, a.repo.Name, pkg, "")
	if err != nil || len(rows) == 0 {
		return nil, false
	}
	requires := map[string]string{}
	vs, _ := listVersionRows(a.db, a.repo.Name, pkg)
	for _, v := range vs {
		var m map[string]string
		if json.Unmarshal([]byte(v.Metadata), &m) == nil {
			requires[v.Version] = m["requires_python"]
		}
	}
	var out []pyFile
	for _, f := range rows {
		out = append(out, pyFile{f.Name, f.SHA256, requires[f.Version]})
	}
	return out, true
}

func (a *artReq) pyRemoteFiles(pkg string) ([]pyFile, bool) {
	rel := "simple/" + pkg + "/"
	body, _, ok := a.upstreamDoc(rel, "text/html", metadataTTL)
	if !ok {
		return nil, false
	}
	base, err := upstreamBase(a.repo)
	if err != nil {
		return nil, false
	}
	page, err := url.Parse(base + "/" + rel)
	if err != nil {
		return nil, false
	}
	var out []pyFile
	for _, m := range pyAnchor.FindAllStringSubmatch(string(body), -1) {
		attrs := map[string]string{}
		for _, at := range pyAttr.FindAllStringSubmatch(m[1], -1) {
			v := at[2]
			if v == "" {
				v = at[3]
			}
			attrs[strings.ToLower(at[1])] = html.UnescapeString(v)
		}
		ref, err := page.Parse(attrs["href"])
		if err != nil || attrs["href"] == "" {
			continue
		}
		f := pyFile{Name: strings.TrimSpace(html.UnescapeString(m[2])), RequiresPython: attrs["data-requires-python"]}
		if h, ok := strings.CutPrefix(ref.Fragment, "sha256="); ok {
			f.SHA256 = h
		}
		ref.Fragment = ""
		a.db.Exec(`INSERT INTO ar_cache (repo, key, content_type, body, fetched) VALUES (?, ?, 'text/uri-list', ?, ?)
			ON CONFLICT (repo, key) DO UPDATE SET body = excluded.body`, a.repo.Name, "pyfile:"+pkg+"/"+f.Name, []byte(ref.String()), tstr(a.s.now()))
		out = append(out, f)
	}
	return out, len(out) > 0
}

func (a *artReq) pyFileGet(pkg, file string) {
	pkg = pyNormalize(pkg)
	for _, leaf := range a.leaves() {
		f, ok := findFileByName(leaf.db, leaf.repo.Name, pkg, file)
		if !ok && leaf.remote() {
			var uri []byte
			if leaf.db.QueryRow(`SELECT body FROM ar_cache WHERE repo = ? AND key = ?`, leaf.repo.Name, "pyfile:"+pkg+"/"+file).Scan(&uri) == nil {
				f, ok = leaf.cachedFile(pkg, pyVersion(file), file, string(uri))
			}
		}
		if ok {
			a.bytes("application/octet-stream", f.Content)
			return
		}
	}
	a.plain(404, "Not found")
}

// pyUpload takes twine's upload: form fields name and version, and the file
// as "content".
func (a *artReq) pyUpload() {
	if !a.writable() {
		return
	}
	meta, data, file, err := uploadParts(a.r, a.body)
	if err != nil || data == nil || file == "" {
		a.plain(400, "The upload needs a content file and the name and version fields, as twine sends them.")
		return
	}
	pkg, version := pyNormalize(meta["name"]), meta["version"]
	if pkg == "" || version == "" {
		a.plain(400, "The upload needs the name and version fields.")
		return
	}
	file = path.Base(file)
	if want := meta["sha256_digest"]; want != "" && want != shaHex(data) {
		a.plain(400, "The file's SHA-256 digest doesn't match sha256_digest.")
		return
	}
	if _, ok := loadFile(a.db, a.repo.Name, pkg, version, file); ok {
		a.plain(409, "File already exists. "+file+" is already in "+a.n.ID+"; versions are immutable.")
		return
	}
	if _, err := a.s.putFileLocked(a.db, a.repo.Name, pkg, version, file, data, false); err != nil {
		a.plain(500, err.Error())
		return
	}
	md, _ := json.Marshal(map[string]string{"requires_python": meta["requires_python"], "summary": meta["summary"]})
	setVersionMetadata(a.db, a.repo.Name, pkg, version, string(md))
	a.plain(200, "OK")
}

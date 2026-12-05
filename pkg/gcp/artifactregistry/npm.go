package artifactregistry

// npm: the registry API that npm publish and npm install use. A version
// is a package version with one .tgz file; dist-tags are the package's tags.

import (
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
)

func npmError(a *artReq, code int, msg string) { a.json(code, map[string]string{"error": msg}) }

func (a *artReq) serveNPM() {
	rest := a.rest
	switch {
	case rest == "-/ping":
		a.json(200, map[string]any{})
		return
	case rest == "-/whoami":
		a.json(200, map[string]string{"username": "gcp-local"})
		return
	case strings.HasPrefix(rest, "-/npm/v1/security/"):
		// npm audits after an install; there are no advisories here.
		a.json(200, map[string]any{})
		return
	case strings.HasPrefix(rest, "-/package/"):
		a.npmDistTags(strings.TrimPrefix(rest, "-/package/"))
		return
	case strings.HasPrefix(rest, "-/") || rest == "":
		npmError(a, 404, "Not found")
		return
	}
	if pkg, file, ok := strings.Cut(rest, "/-/"); ok {
		a.npmTarball(pkg, file)
		return
	}
	switch a.r.Method {
	case http.MethodGet, http.MethodHead:
		doc, ok := a.npmPackument(rest)
		if !ok {
			npmError(a, 404, "Not found")
			return
		}
		a.json(200, doc)
	case http.MethodPut:
		a.npmPublish(rest)
	default:
		npmError(a, 405, "Method not allowed")
	}
}

// npmPackument is the document npm install reads for a package, merged
// across a virtual repository's upstreams.
func (a *artReq) npmPackument(pkg string) (map[string]any, bool) {
	var out map[string]any
	for _, leaf := range a.leaves() {
		doc, ok := leaf.npmDoc(pkg)
		if !ok {
			continue
		}
		if out == nil {
			out = doc
			continue
		}
		for _, key := range []string{"versions", "dist-tags", "time"} {
			dst, _ := out[key].(map[string]any)
			src, _ := doc[key].(map[string]any)
			if dst == nil {
				dst = map[string]any{}
				out[key] = dst
			}
			for k, v := range src {
				if _, have := dst[k]; !have {
					dst[k] = v
				}
			}
		}
	}
	return out, out != nil
}

// npmDoc is one repository's packument: built from what it stores, or
// fetched from the upstream of a remote repository.
func (a *artReq) npmDoc(pkg string) (map[string]any, bool) {
	if a.remote() {
		return a.npmRemoteDoc(pkg)
	}
	vs, err := listVersionRows(a.db, a.repo.Name, pkg)
	if err != nil || len(vs) == 0 {
		return nil, false
	}
	versions := map[string]any{}
	times := map[string]any{}
	var created, modified string
	for _, v := range vs {
		doc := map[string]any{"name": pkg, "version": v.Version}
		if v.Metadata != "" {
			json.Unmarshal([]byte(v.Metadata), &doc)
		}
		files, _ := listFiles(a.db, a.repo.Name, pkg, v.Version)
		if len(files) > 0 {
			dist, _ := doc["dist"].(map[string]any)
			if dist == nil {
				dist = map[string]any{}
			}
			dist["tarball"] = a.base + "/" + pkg + "/-/" + files[0].Name
			doc["dist"] = dist
		}
		versions[v.Version] = doc
		times[v.Version] = tstr(v.Created)
		if created == "" || tstr(v.Created) < created {
			created = tstr(v.Created)
		}
		if tstr(v.Updated) > modified {
			modified = tstr(v.Updated)
		}
	}
	times["created"], times["modified"] = created, modified
	tags := map[string]any{}
	for t, v := range packageTags(a.db, a.repo.Name, pkg) {
		tags[t] = v
	}
	return map[string]any{"_id": pkg, "name": pkg, "dist-tags": tags, "versions": versions, "time": times}, true
}

func (a *artReq) npmRemoteDoc(pkg string) (map[string]any, bool) {
	body, _, ok := a.upstreamDoc(strings.ReplaceAll(pkg, "/", "%2F"), "application/json", metadataTTL)
	if !ok {
		return nil, false
	}
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil || doc["versions"] == nil {
		return nil, false
	}
	versions, _ := doc["versions"].(map[string]any)
	for _, v := range versions {
		vd, _ := v.(map[string]any)
		dist, _ := vd["dist"].(map[string]any)
		up, _ := dist["tarball"].(string)
		if up == "" {
			continue
		}
		u, err := url.Parse(up)
		if err != nil {
			continue
		}
		file := path.Base(u.Path)
		// Remember where the upstream keeps the tarball for when it's asked for.
		a.db.Exec(`INSERT INTO ar_cache (repo, key, content_type, body, fetched) VALUES (?, ?, 'text/uri-list', ?, ?)
			ON CONFLICT (repo, key) DO UPDATE SET body = excluded.body`, a.repo.Name, "tarball:"+pkg+"/"+file, []byte(up), tstr(a.s.now()))
		dist["tarball"] = a.base + "/" + pkg + "/-/" + file
	}
	return doc, true
}

func (a *artReq) npmTarball(pkg, file string) {
	if !a.read() {
		npmError(a, 405, "Method not allowed")
		return
	}
	for _, leaf := range a.leaves() {
		f, ok := leaf.npmFile(pkg, file)
		if ok {
			a.bytes("application/octet-stream", f.Content)
			return
		}
	}
	npmError(a, 404, "Not found")
}

func (a *artReq) npmFile(pkg, file string) (fileRow, bool) {
	if f, ok := findFileByName(a.db, a.repo.Name, pkg, file); ok {
		return f, true
	}
	if !a.remote() {
		return fileRow{}, false
	}
	// name-1.0.0.tgz: the version follows the package's own name.
	version := strings.TrimSuffix(strings.TrimPrefix(file, path.Base(pkg)+"-"), ".tgz")
	rel := pkg + "/-/" + file
	var uri []byte
	if a.db.QueryRow(`SELECT body FROM ar_cache WHERE repo = ? AND key = ?`, a.repo.Name, "tarball:"+pkg+"/"+file).Scan(&uri) == nil {
		rel = string(uri)
	}
	return a.cachedFile(pkg, version, file, rel)
}

func (a *artReq) npmPublish(pkg string) {
	if !a.writable() {
		return
	}
	var doc struct {
		Name        string                    `json:"name"`
		DistTags    map[string]string         `json:"dist-tags"`
		Versions    map[string]map[string]any `json:"versions"`
		Attachments map[string]struct {
			Data string `json:"data"`
		} `json:"_attachments"`
	}
	if err := json.Unmarshal(a.body, &doc); err != nil {
		npmError(a, 400, "The publish request isn't valid JSON: "+err.Error())
		return
	}
	if doc.Name != pkg || len(doc.Versions) == 0 {
		npmError(a, 400, "The publish request needs the package name "+pkg+" and a version.")
		return
	}
	type upload struct {
		version string
		meta    map[string]any
		data    []byte
	}
	var uploads []upload
	for version, meta := range doc.Versions {
		if _, ok := getVersionRow(a.db, a.repo.Name, pkg, version); ok {
			npmError(a, 409, fmt.Sprintf("You cannot publish over the previously published version %s.", version))
			return
		}
		att, ok := doc.Attachments[pkg+"-"+version+".tgz"]
		if !ok && len(doc.Attachments) == 1 {
			for _, v := range doc.Attachments {
				att, ok = v, true
			}
		}
		if !ok {
			npmError(a, 400, "The publish request has no tarball for version "+version+".")
			return
		}
		data, err := base64.StdEncoding.DecodeString(att.Data)
		if err != nil {
			npmError(a, 400, "The tarball for version "+version+" isn't base64.")
			return
		}
		uploads = append(uploads, upload{version, meta, data})
	}
	sort.Slice(uploads, func(i, j int) bool { return uploads[i].version < uploads[j].version })
	for _, u := range uploads {
		file := path.Base(pkg) + "-" + u.version + ".tgz"
		if _, err := a.s.putFileLocked(a.db, a.repo.Name, pkg, u.version, file, u.data, false); err != nil {
			npmError(a, 500, err.Error())
			return
		}
		sum1 := sha1.Sum(u.data)
		sum512 := sha512.Sum512(u.data)
		u.meta["dist"] = map[string]any{"shasum": hex.EncodeToString(sum1[:]), "integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum512[:])}
		delete(u.meta, "_id")
		meta, _ := json.Marshal(u.meta)
		if err := setVersionMetadata(a.db, a.repo.Name, pkg, u.version, string(meta)); err != nil {
			npmError(a, 500, err.Error())
			return
		}
	}
	for tag, version := range doc.DistTags {
		if _, ok := getVersionRow(a.db, a.repo.Name, pkg, version); ok {
			setPackageTag(a.db, a.repo.Name, pkg, tag, version)
		}
	}
	a.json(200, map[string]any{"ok": true, "id": pkg})
}

// npmDistTags serves npm dist-tag: .../PACKAGE/dist-tags[/TAG].
func (a *artReq) npmDistTags(rest string) {
	pkg, tag, _ := strings.Cut(rest, "/dist-tags")
	tag = strings.TrimPrefix(tag, "/")
	if pkg == "" || !strings.Contains(rest, "/dist-tags") {
		npmError(a, 404, "Not found")
		return
	}
	switch a.r.Method {
	case http.MethodGet, http.MethodHead:
		doc, ok := a.npmPackument(pkg)
		if !ok {
			npmError(a, 404, "Not found")
			return
		}
		a.json(200, doc["dist-tags"])
	case http.MethodPut, http.MethodDelete:
		if !a.writable() {
			return
		}
		if _, ok := getPackageRow(a.db, a.repo.Name, pkg); !ok || tag == "" {
			npmError(a, 404, "Not found")
			return
		}
		if a.r.Method == http.MethodDelete {
			deletePackageTag(a.db, a.repo.Name, pkg, tag)
			a.json(200, map[string]any{"ok": true})
			return
		}
		var version string
		if json.Unmarshal(a.body, &version) != nil {
			npmError(a, 400, "The body of a dist-tag request is the version, as a JSON string.")
			return
		}
		if _, ok := getVersionRow(a.db, a.repo.Name, pkg, version); !ok {
			npmError(a, 404, "Version "+version+" isn't published.")
			return
		}
		setPackageTag(a.db, a.repo.Name, pkg, tag, version)
		a.json(200, map[string]any{"ok": true})
	default:
		npmError(a, 405, "Method not allowed")
	}
}

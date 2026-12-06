package artifactregistry

// The store for every format except Docker: packages, versions, files and
// tags, as the Artifact Registry API shows them. The native protocols (npm,
// Maven, Python, apt, yum, Go) read and write the same rows the API lists,
// so an upload through a tool shows up in the API and a delete through the
// API removes what the tool sees.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"sort"
	"strings"
	"time"
)

const genericSchema = `
CREATE TABLE ar_packages (
	repo TEXT NOT NULL,
	name TEXT NOT NULL,
	create_time TEXT NOT NULL,
	update_time TEXT NOT NULL,
	annotations TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY (repo, name)
);
CREATE TABLE ar_versions (
	repo TEXT NOT NULL,
	package TEXT NOT NULL,
	version TEXT NOT NULL,
	create_time TEXT NOT NULL,
	update_time TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	metadata TEXT NOT NULL DEFAULT '',
	annotations TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY (repo, package, version)
);
CREATE TABLE ar_files (
	repo TEXT NOT NULL,
	package TEXT NOT NULL,
	version TEXT NOT NULL,
	name TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	size INTEGER NOT NULL,
	create_time TEXT NOT NULL,
	update_time TEXT NOT NULL,
	fetch_time TEXT NOT NULL DEFAULT '',
	annotations TEXT NOT NULL DEFAULT '{}',
	meta TEXT NOT NULL DEFAULT '',
	content BLOB NOT NULL,
	PRIMARY KEY (repo, package, version, name)
);
CREATE TABLE ar_pkgtags (
	repo TEXT NOT NULL,
	package TEXT NOT NULL,
	tag TEXT NOT NULL,
	version TEXT NOT NULL,
	PRIMARY KEY (repo, package, tag)
);
CREATE TABLE ar_cache (
	repo TEXT NOT NULL,
	key TEXT NOT NULL,
	content_type TEXT NOT NULL,
	body BLOB NOT NULL,
	fetched TEXT NOT NULL,
	PRIMARY KEY (repo, key)
);
CREATE TABLE ar_rules (
	repo TEXT NOT NULL,
	id TEXT NOT NULL,
	spec TEXT NOT NULL,
	PRIMARY KEY (repo, id)
);
CREATE TABLE ar_attachments (
	repo TEXT NOT NULL,
	id TEXT NOT NULL,
	spec TEXT NOT NULL,
	PRIMARY KEY (repo, id)
);
CREATE TABLE ar_cleanup_runs (
	repo TEXT PRIMARY KEY,
	last_run TEXT NOT NULL
);
CREATE TABLE ar_cleanup_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo TEXT NOT NULL,
	time TEXT NOT NULL,
	version TEXT NOT NULL,
	dry_run INTEGER NOT NULL
);
`

// genericTables are the tables DeleteRepository clears for a repository.
var genericTables = []string{"ar_packages", "ar_versions", "ar_files", "ar_pkgtags", "ar_cache", "ar_rules", "ar_attachments", "ar_cleanup_runs", "ar_cleanup_log", "ar_apt_keys"}

func tstr(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func ptime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

type fileRow struct {
	Pkg, Version, Name, SHA256 string
	Size                       int64
	Created, Updated, Fetched  time.Time
	Annotations                string
	Content                    []byte // only set by loadFile
}

type versionRow struct {
	Pkg, Version, Description, Metadata, Annotations string
	Created, Updated                                 time.Time
}

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// putFileLocked stores a file, creating its package and version when they're
// new. replaced says the file was already there. fetched marks content that
// was cached from an upstream repository.
type fileWriter interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

func (s *Service) putFileLocked(db fileWriter, repo, pkg, version, name string, content []byte, fetched bool) (replaced bool, err error) {
	now := tstr(s.now())
	if _, err := db.Exec(`INSERT INTO ar_packages (repo, name, create_time, update_time) VALUES (?, ?, ?, ?)
		ON CONFLICT (repo, name) DO UPDATE SET update_time = excluded.update_time`, repo, pkg, now, now); err != nil {
		return false, err
	}
	if _, err := db.Exec(`INSERT INTO ar_versions (repo, package, version, create_time, update_time) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (repo, package, version) DO UPDATE SET update_time = excluded.update_time`, repo, pkg, version, now, now); err != nil {
		return false, err
	}
	var created string
	switch err := db.QueryRow(`SELECT create_time FROM ar_files WHERE repo = ? AND package = ? AND version = ? AND name = ?`, repo, pkg, version, name).Scan(&created); err {
	case nil:
		replaced = true
	case sql.ErrNoRows:
		created = now
	default:
		return false, err
	}
	fetch := ""
	if fetched {
		fetch = now
	}
	_, err = db.Exec(`INSERT INTO ar_files (repo, package, version, name, sha256, size, create_time, update_time, fetch_time, content)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo, package, version, name) DO UPDATE SET sha256 = excluded.sha256, size = excluded.size,
		update_time = excluded.update_time, fetch_time = excluded.fetch_time, content = excluded.content`,
		repo, pkg, version, name, shaHex(content), len(content), created, now, fetch, content)
	return replaced, err
}

func scanFile(sc interface{ Scan(...any) error }, withContent bool) (fileRow, error) {
	var f fileRow
	var c, u, fe string
	var err error
	if withContent {
		err = sc.Scan(&f.Pkg, &f.Version, &f.Name, &f.SHA256, &f.Size, &c, &u, &fe, &f.Annotations, &f.Content)
	} else {
		err = sc.Scan(&f.Pkg, &f.Version, &f.Name, &f.SHA256, &f.Size, &c, &u, &fe, &f.Annotations)
	}
	f.Created, f.Updated = ptime(c), ptime(u)
	if fe != "" {
		f.Fetched = ptime(fe)
	}
	return f, err
}

const fileCols = `package, version, name, sha256, size, create_time, update_time, fetch_time, annotations`

func loadFile(db *sql.DB, repo, pkg, version, name string) (fileRow, bool) {
	f, err := scanFile(db.QueryRow(`SELECT `+fileCols+`, content FROM ar_files WHERE repo = ? AND package = ? AND version = ? AND name = ?`,
		repo, pkg, version, name), true)
	return f, err == nil
}

// findFileByName finds a file by its name alone, for protocols whose paths
// don't say which version it belongs to.
func findFileByName(db *sql.DB, repo, pkg, name string) (fileRow, bool) {
	f, err := scanFile(db.QueryRow(`SELECT `+fileCols+`, content FROM ar_files WHERE repo = ? AND package = ? AND name = ? ORDER BY version LIMIT 1`,
		repo, pkg, name), true)
	return f, err == nil
}

// listFiles lists files without their content. An empty pkg or version
// matches all.
func listFiles(db *sql.DB, repo, pkg, version string) ([]fileRow, error) {
	q := `SELECT ` + fileCols + ` FROM ar_files WHERE repo = ?`
	args := []any{repo}
	if pkg != "" {
		q += ` AND package = ?`
		args = append(args, pkg)
	}
	if version != "" {
		q += ` AND version = ?`
		args = append(args, version)
	}
	rows, err := db.Query(q+` ORDER BY package, version, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fileRow
	for rows.Next() {
		f, err := scanFile(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func listVersionRows(db *sql.DB, repo, pkg string) ([]versionRow, error) {
	q := `SELECT package, version, create_time, update_time, description, metadata, annotations FROM ar_versions WHERE repo = ?`
	args := []any{repo}
	if pkg != "" {
		q += ` AND package = ?`
		args = append(args, pkg)
	}
	rows, err := db.Query(q+` ORDER BY package, version`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []versionRow
	for rows.Next() {
		var v versionRow
		var c, u string
		if err := rows.Scan(&v.Pkg, &v.Version, &c, &u, &v.Description, &v.Metadata, &v.Annotations); err != nil {
			return nil, err
		}
		v.Created, v.Updated = ptime(c), ptime(u)
		out = append(out, v)
	}
	return out, rows.Err()
}

func getVersionRow(db *sql.DB, repo, pkg, version string) (versionRow, bool) {
	vs, err := listVersionRowsOne(db, repo, pkg, version)
	return vs, err == nil
}

func listVersionRowsOne(db *sql.DB, repo, pkg, version string) (versionRow, error) {
	var v versionRow
	var c, u string
	err := db.QueryRow(`SELECT package, version, create_time, update_time, description, metadata, annotations FROM ar_versions
		WHERE repo = ? AND package = ? AND version = ?`, repo, pkg, version).Scan(&v.Pkg, &v.Version, &c, &u, &v.Description, &v.Metadata, &v.Annotations)
	v.Created, v.Updated = ptime(c), ptime(u)
	return v, err
}

func setVersionMetadata(db *sql.DB, repo, pkg, version, meta string) error {
	_, err := db.Exec(`UPDATE ar_versions SET metadata = ? WHERE repo = ? AND package = ? AND version = ?`, meta, repo, pkg, version)
	return err
}

type packageRow struct {
	Name, Annotations string
	Created, Updated  time.Time
}

func listPackageRows(db *sql.DB, repo string) ([]packageRow, error) {
	rows, err := db.Query(`SELECT name, create_time, update_time, annotations FROM ar_packages WHERE repo = ? ORDER BY name`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []packageRow
	for rows.Next() {
		var p packageRow
		var c, u string
		if err := rows.Scan(&p.Name, &c, &u, &p.Annotations); err != nil {
			return nil, err
		}
		p.Created, p.Updated = ptime(c), ptime(u)
		out = append(out, p)
	}
	return out, rows.Err()
}

func getPackageRow(db *sql.DB, repo, pkg string) (packageRow, bool) {
	var p packageRow
	var c, u string
	err := db.QueryRow(`SELECT name, create_time, update_time, annotations FROM ar_packages WHERE repo = ? AND name = ?`, repo, pkg).Scan(&p.Name, &c, &u, &p.Annotations)
	p.Created, p.Updated = ptime(c), ptime(u)
	return p, err == nil
}

// packageTags maps a package's tags to the versions they name.
func packageTags(db *sql.DB, repo, pkg string) map[string]string {
	out := map[string]string{}
	rows, err := db.Query(`SELECT tag, version FROM ar_pkgtags WHERE repo = ? AND package = ?`, repo, pkg)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var t, v string
		rows.Scan(&t, &v)
		out[t] = v
	}
	return out
}

func setPackageTag(db fileWriter, repo, pkg, tag, version string) error {
	_, err := db.Exec(`INSERT INTO ar_pkgtags (repo, package, tag, version) VALUES (?, ?, ?, ?)
		ON CONFLICT (repo, package, tag) DO UPDATE SET version = excluded.version`, repo, pkg, tag, version)
	return err
}

func deletePackageTag(db *sql.DB, repo, pkg, tag string) (bool, error) {
	res, err := db.Exec(`DELETE FROM ar_pkgtags WHERE repo = ? AND package = ? AND tag = ?`, repo, pkg, tag)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// deleteVersionRows removes a version with its files and tags, and its
// package when that was the last version.
func deleteVersionRows(db *sql.DB, repo, pkg, version string) error {
	for _, q := range []string{
		`DELETE FROM ar_files WHERE repo = ? AND package = ? AND version = ?`,
		`DELETE FROM ar_pkgtags WHERE repo = ? AND package = ? AND version = ?`,
		`DELETE FROM ar_versions WHERE repo = ? AND package = ? AND version = ?`,
	} {
		if _, err := db.Exec(q, repo, pkg, version); err != nil {
			return err
		}
	}
	var left int
	db.QueryRow(`SELECT COUNT(*) FROM ar_versions WHERE repo = ? AND package = ?`, repo, pkg).Scan(&left)
	if left == 0 {
		return deletePackageRows(db, repo, pkg)
	}
	return nil
}

func deletePackageRows(db *sql.DB, repo, pkg string) error {
	for _, q := range []string{
		`DELETE FROM ar_files WHERE repo = ? AND package = ?`,
		`DELETE FROM ar_pkgtags WHERE repo = ? AND package = ?`,
		`DELETE FROM ar_versions WHERE repo = ? AND package = ?`,
		`DELETE FROM ar_packages WHERE repo = ? AND name = ?`,
	} {
		if _, err := db.Exec(q, repo, pkg); err != nil {
			return err
		}
	}
	return nil
}

// deleteFileRow removes one file, and its version and package when nothing
// is left in them.
func deleteFileRow(db *sql.DB, repo string, f fileRow) error {
	if _, err := db.Exec(`DELETE FROM ar_files WHERE repo = ? AND package = ? AND version = ? AND name = ?`, repo, f.Pkg, f.Version, f.Name); err != nil {
		return err
	}
	var left int
	db.QueryRow(`SELECT COUNT(*) FROM ar_files WHERE repo = ? AND package = ? AND version = ?`, repo, f.Pkg, f.Version).Scan(&left)
	if left == 0 {
		return deleteVersionRows(db, repo, f.Pkg, f.Version)
	}
	return nil
}

// sortedVersions orders version names oldest first by compareVersions.
func sortedVersions(vs []string) []string {
	out := append([]string(nil), vs...)
	sort.SliceStable(out, func(i, j int) bool { return compareVersions(out[i], out[j]) < 0 })
	return out
}

// compareVersions orders versions the way package tools mostly do: by the
// numeric and text parts in turn, with a pre-release (-rc1, -SNAPSHOT) before
// its release. A leading "v" is ignored.
func compareVersions(a, b string) int {
	a, b = strings.TrimPrefix(a, "v"), strings.TrimPrefix(b, "v")
	ac, apre, _ := strings.Cut(a, "-")
	bc, bpre, _ := strings.Cut(b, "-")
	if c := compareDotted(ac, bc); c != 0 {
		return c
	}
	switch {
	case apre == "" && bpre != "":
		return 1
	case apre != "" && bpre == "":
		return -1
	}
	return compareDotted(apre, bpre)
}

func compareDotted(a, b string) int {
	as, bs := strings.FieldsFunc(a, func(r rune) bool { return r == '.' || r == '+' }), strings.FieldsFunc(b, func(r rune) bool { return r == '.' || r == '+' })
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y string
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xn, xok := atoi(x)
		yn, yok := atoi(y)
		switch {
		case xok && yok:
			if xn != yn {
				if xn < yn {
					return -1
				}
				return 1
			}
		case x != y:
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func atoi(s string) (int, bool) {
	if s == "" {
		return 0, true
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' || n > 1<<40 {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}

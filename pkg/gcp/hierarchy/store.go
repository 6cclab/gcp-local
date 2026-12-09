package hierarchy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/local"
)

// Projects tells the hierarchy where projects sit. The gateway keeps each
// project's parent with the rest of its metadata and implements it.
type Projects interface {
	// Parent returns the folder ("folders/1") or organization
	// ("organizations/2") a project is under, or "".
	Parent(project string) string
	// Under returns the active projects directly under a folder or
	// organization.
	Under(parent string) []string
}

// Options configures a Store.
type Options struct {
	// StateDir is gcp-local's home; the store keeps its database in
	// StateDir/hierarchy.
	StateDir string
	// Organization is the home's organization, if it has one.
	Organization gcplocal.OrganizationConfig
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Store keeps the organization's folders, Cloud Identity groups and their
// memberships, the IAM policies of organizations and folders, and the
// operations the APIs return.
type Store struct {
	dir      string
	org      gcplocal.OrganizationConfig
	now      func() time.Time
	projects Projects

	mu sync.Mutex
	db *sql.DB
}

// Open returns a store. The database is created when first needed, so a home
// that never uses the hierarchy has no file for it.
func Open(o Options) *Store {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	return &Store{dir: Dir(o.StateDir), org: o.Organization, now: now}
}

// Dir is where the store keeps its database, under the state directory.
// `stackyard gcp reset` for every project deletes it with them: folders and
// groups would otherwise outlive the projects and the Terraform state that
// made them.
func Dir(stateDir string) string { return filepath.Join(stateDir, "hierarchy") }

// SetProjects tells the store where to find projects.
func (s *Store) SetProjects(p Projects) { s.projects = p }

// Close closes the database.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

var migrations = []string{`
CREATE TABLE hier_folders (id TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE hier_operations (name TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE hier_counters (name TEXT PRIMARY KEY, value INTEGER NOT NULL);
CREATE TABLE identity_groups (id TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE, spec TEXT NOT NULL);
CREATE TABLE identity_memberships (
	id       TEXT PRIMARY KEY,
	group_id TEXT NOT NULL,
	member   TEXT NOT NULL,
	spec     TEXT NOT NULL,
	UNIQUE (group_id, member)
);
CREATE INDEX identity_memberships_member ON identity_memberships (member);
`}

// openLocked opens the database. Callers hold s.mu.
func (s *Store) openLocked() (*sql.DB, error) {
	if s.db != nil {
		return s.db, nil
	}
	db, err := local.OpenDB(s.dir)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "hierarchy", migrations); err != nil {
		db.Close()
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.db = db
	return db, nil
}

// DB returns the database, for the IAM service to keep the deny policies of
// folders and the organization in.
func (s *Store) DB() (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openLocked()
}

// existingLocked is openLocked for a read that has nothing to find when the
// database was never created.
func (s *Store) existingLocked() (*sql.DB, error) {
	if s.db == nil {
		if _, err := os.Stat(filepath.Join(s.dir, local.DBFile)); err != nil {
			return nil, nil
		}
	}
	return s.openLocked()
}

// Error is a refused call, in Google's REST error shape.
type Error struct {
	Code    int
	Status  string
	Message string
}

func (e *Error) Error() string { return e.Message }

func errorf(code int, status, format string, args ...any) *Error {
	return &Error{code, status, fmt.Sprintf(format, args...)}
}

func notFound(perm, resource string) *Error {
	return errorf(403, "PERMISSION_DENIED",
		"Permission '%s' denied on resource '//cloudresourcemanager.googleapis.com/%s' (or it may not exist).", perm, resource)
}

func (s *Store) stamp() string { return s.now().UTC().Format(time.RFC3339Nano) }

// next returns the next number of a counter, inside tx.
func next(tx *sql.Tx, name string) (int64, error) {
	if _, err := tx.Exec(`INSERT INTO hier_counters (name, value) VALUES (?, 1)
		ON CONFLICT (name) DO UPDATE SET value = value + 1`, name); err != nil {
		return 0, err
	}
	var n int64
	err := tx.QueryRow(`SELECT value FROM hier_counters WHERE name = ?`, name).Scan(&n)
	return n, err
}

// ---- Organization ----

// OrganizationName is "organizations/ID", or "" when the home has none.
func (s *Store) OrganizationName() string {
	if s.org.ID == "" {
		return ""
	}
	return "organizations/" + s.org.ID
}

// CustomerID is the organization's Cloud Identity customer ID, derived from
// its ID so it is stable.
func (s *Store) CustomerID() string {
	n, _ := strconv.ParseUint(s.org.ID, 10, 64)
	return "C0" + strconv.FormatUint(n%0x10000000+0x1000000, 36)
}

func (s *Store) organizationV3() map[string]any {
	now := s.stamp()
	return map[string]any{
		"name": s.OrganizationName(), "displayName": s.org.DisplayName, "directoryCustomerId": s.CustomerID(),
		"state": "ACTIVE", "createTime": now, "updateTime": now, "etag": "gcp-local",
	}
}

func (s *Store) organizationV1() map[string]any {
	return map[string]any{
		"name": s.OrganizationName(), "displayName": s.org.DisplayName, "creationTime": s.stamp(),
		"lifecycleState": "ACTIVE", "owner": map[string]any{"directoryCustomerId": s.CustomerID()},
	}
}

// matchOrganization reports whether the organization satisfies a search
// filter such as "domain:example.com" or "directoryCustomerId:C0abc"; an
// empty filter matches.
func (s *Store) matchOrganization(filter string) bool {
	for _, term := range strings.Fields(filter) {
		key, value, ok := strings.Cut(term, ":")
		if !ok {
			continue
		}
		value = strings.Trim(value, `"'`)
		switch strings.ToLower(key) {
		case "domain", "displayname":
			if !strings.EqualFold(value, s.org.DisplayName) {
				return false
			}
		case "directorycustomerid":
			if !strings.EqualFold(value, s.CustomerID()) {
				return false
			}
		case "name":
			if value != s.OrganizationName() {
				return false
			}
		}
	}
	return true
}

// ---- Folders ----

// Folder is a Resource Manager folder, as the v3 API writes it.
type Folder struct {
	Name        string `json:"name"`
	Parent      string `json:"parent"`
	DisplayName string `json:"displayName"`
	State       string `json:"state"`
	CreateTime  string `json:"createTime"`
	UpdateTime  string `json:"updateTime"`
	DeleteTime  string `json:"deleteTime,omitempty"`
	Etag        string `json:"etag"`
}

func (f Folder) id() string { return strings.TrimPrefix(f.Name, "folders/") }

func (f Folder) active() bool { return f.State == "ACTIVE" }

func folderEtag(f Folder) string {
	f.Etag = ""
	data, _ := json.Marshal(f)
	sum := uint64(14695981039346656037)
	for _, b := range data {
		sum = (sum ^ uint64(b)) * 1099511628211
	}
	return strconv.FormatUint(sum, 16)
}

func loadFolders(db *sql.DB) (map[string]Folder, error) {
	rows, err := db.Query(`SELECT spec FROM hier_folders ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Folder{}
	for rows.Next() {
		var spec string
		var f Folder
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(spec), &f); err != nil {
			return nil, err
		}
		out[f.Name] = f
	}
	return out, rows.Err()
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

func saveFolder(db execer, f Folder) error {
	f.Etag = folderEtag(f)
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO hier_folders (id, spec) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET spec = excluded.spec`, f.id(), string(data))
	return err
}

// folderParent is the parent function over a loaded set of folders.
func folderParent(folders map[string]Folder) func(string) string {
	return func(name string) string { return folders[name].Parent }
}

// parentActiveLocked checks that a folder or project can be put under
// parent: the organization, or a folder that is ACTIVE.
func (s *Store) parentActiveLocked(folders map[string]Folder, parent string) *Error {
	switch {
	case strings.HasPrefix(parent, "organizations/"):
		if s.org.ID == "" || parent != s.OrganizationName() {
			return notFound("resourcemanager.organizations.get", parent)
		}
	case strings.HasPrefix(parent, "folders/"):
		f, ok := folders[parent]
		if !ok {
			return notFound("resourcemanager.folders.get", parent)
		}
		if !f.active() {
			return errorf(400, "FAILED_PRECONDITION", "The parent folder %s is not active: it is %s.", parent, f.State)
		}
	default:
		return errorf(400, "INVALID_ARGUMENT", "Invalid parent %q: use organizations/ID or folders/ID.", parent)
	}
	return nil
}

// CheckParent reports why a project can't be put under parent ("folders/1" or
// "organizations/2"), or nil when it can. A home with no organization has
// nothing to check a parent against, so it keeps the parent as sent.
func (s *Store) CheckParent(parent string) *Error {
	if s.org.ID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(parent, "folders/") {
		db, err := s.openLocked()
		if err != nil {
			return errorf(500, "INTERNAL", "%v", err)
		}
		folders, err := loadFolders(db)
		if err != nil {
			return errorf(500, "INTERNAL", "%v", err)
		}
		return s.parentActiveLocked(folders, parent)
	}
	return s.parentActiveLocked(nil, parent)
}

func validDisplayName(name string) bool {
	{
		runes := []rune(name)
		if len(runes) < 3 || len(runes) > 30 {
			return false
		}
		alnum := func(r rune) bool {
			return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127 && strings.ToUpper(string(r)) != strings.ToLower(string(r))
		}
		for i, r := range runes {
			edge := i == 0 || i == len(runes)-1
			switch {
			case alnum(r):
			case !edge && (r == ' ' || r == '-' || r == '_'):
			default:
				return false
			}
		}
		return true
	}
}

const badDisplayName = "The folder's display name must be 3 to 30 characters: letters, digits, spaces, hyphens and underscores, starting and ending with a letter or digit."

func siblingNamed(folders map[string]Folder, parent, displayName, except string) bool {
	for _, f := range folders {
		if f.Parent == parent && f.active() && f.Name != except && strings.EqualFold(f.DisplayName, displayName) {
			return true
		}
	}
	return false
}

func duplicateName(displayName string) *Error {
	return errorf(409, "ALREADY_EXISTS", "A folder with the display name %q already exists under this parent.", displayName)
}

// CreateFolder makes a folder under an organization or another folder.
func (s *Store) CreateFolder(parent, displayName string) (Folder, *Error) {
	if !validDisplayName(displayName) {
		return Folder{}, errorf(400, "INVALID_ARGUMENT", "%s", badDisplayName)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	folders, err := loadFolders(db)
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	if e := s.parentActiveLocked(folders, parent); e != nil {
		return Folder{}, e
	}
	if FolderDepth(parent, folderParent(folders)) >= MaxFolderDepth {
		return Folder{}, errorf(400, "FAILED_PRECONDITION", "Folders can be at most %d levels deep: %s is at the limit.", MaxFolderDepth, parent)
	}
	if siblingNamed(folders, parent, displayName, "") {
		return Folder{}, duplicateName(displayName)
	}
	tx, err := db.Begin()
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	defer tx.Rollback()
	n, err := next(tx, "folder")
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	now := s.stamp()
	f := Folder{Name: "folders/" + strconv.FormatInt(100000000000+n, 10), Parent: parent, DisplayName: displayName,
		State: "ACTIVE", CreateTime: now, UpdateTime: now}
	if err := saveFolder(tx, f); err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	if err := tx.Commit(); err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	f.Etag = folderEtag(f)
	return f, nil
}

// GetFolder returns a folder in any state.
func (s *Store) GetFolder(name string) (Folder, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return Folder{}, notFound("resourcemanager.folders.get", name)
	}
	folders, err := loadFolders(db)
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	f, ok := folders[name]
	if !ok {
		return Folder{}, notFound("resourcemanager.folders.get", name)
	}
	return f, nil
}

// ListFolders returns the folders directly under parent, by name.
func (s *Store) ListFolders(parent string, showDeleted bool) ([]Folder, *Error) {
	return s.filterFolders(func(f Folder) bool {
		return f.Parent == parent && (showDeleted || f.active())
	})
}

// SearchFolders returns the folders that match a query: terms joined by
// AND, each displayName:text (contains), displayName=text, parent=name,
// state=ACTIVE or name=folders/ID. Without a state term only ACTIVE folders
// match.
func (s *Store) SearchFolders(query string) ([]Folder, *Error) {
	var terms [][3]string
	state := false
	for _, t := range splitQuery(query) {
		key, op, value := splitTerm(t)
		if key == "" {
			continue
		}
		state = state || strings.EqualFold(key, "state") || strings.EqualFold(key, "lifecycleState")
		terms = append(terms, [3]string{strings.ToLower(key), op, value})
	}
	return s.filterFolders(func(f Folder) bool {
		if !state && !f.active() {
			return false
		}
		for _, t := range terms {
			var have string
			switch t[0] {
			case "displayname":
				have = f.DisplayName
			case "parent":
				have = f.Parent
			case "state", "lifecyclestate":
				have = f.State
			case "name":
				have = f.Name
			default:
				return false
			}
			if t[1] == ":" && t[0] == "displayname" {
				if !strings.Contains(strings.ToLower(have), strings.ToLower(t[2])) {
					return false
				}
			} else if !strings.EqualFold(have, t[2]) {
				return false
			}
		}
		return true
	})
}

// splitQuery splits a search query into its terms, dropping the ANDs.
func splitQuery(q string) []string {
	var out []string
	for _, t := range strings.Fields(q) {
		if !strings.EqualFold(t, "AND") {
			out = append(out, t)
		}
	}
	return out
}

func splitTerm(t string) (key, op, value string) {
	i := strings.IndexAny(t, ":=")
	if i <= 0 {
		return "", "", ""
	}
	return t[:i], t[i : i+1], strings.Trim(t[i+1:], `"'`)
}

func (s *Store) filterFolders(keep func(Folder) bool) ([]Folder, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return nil, nil
	}
	folders, err := loadFolders(db)
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	var out []Folder
	for _, f := range folders {
		if keep(f) {
			out = append(out, f)
		}
	}
	sortFolders(out)
	return out, nil
}

func sortFolders(fs []Folder) {
	slices.SortFunc(fs, func(a, b Folder) int { return strings.Compare(a.Name, b.Name) })
}

// updateFolder loads a folder, lets change edit it (or refuse), and saves it.
func (s *Store) updateFolder(name string, change func(folders map[string]Folder, f *Folder) *Error) (Folder, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return Folder{}, notFound("resourcemanager.folders.get", name)
	}
	folders, err := loadFolders(db)
	if err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	f, ok := folders[name]
	if !ok {
		return Folder{}, notFound("resourcemanager.folders.get", name)
	}
	if e := change(folders, &f); e != nil {
		return Folder{}, e
	}
	f.UpdateTime = s.stamp()
	if err := saveFolder(db, f); err != nil {
		return Folder{}, errorf(500, "INTERNAL", "%v", err)
	}
	f.Etag = folderEtag(f)
	return f, nil
}

// RenameFolder changes a folder's display name. A non-empty etag must match.
func (s *Store) RenameFolder(name, displayName, etag string) (Folder, *Error) {
	if !validDisplayName(displayName) {
		return Folder{}, errorf(400, "INVALID_ARGUMENT", "%s", badDisplayName)
	}
	return s.updateFolder(name, func(folders map[string]Folder, f *Folder) *Error {
		if etag != "" && etag != f.Etag {
			return errorf(409, "ABORTED", "The folder changed since it was read (etag mismatch). Read it again and retry.")
		}
		if !f.active() {
			return errorf(400, "FAILED_PRECONDITION", "%s is %s: undelete it first.", f.Name, f.State)
		}
		if siblingNamed(folders, f.Parent, displayName, f.Name) {
			return duplicateName(displayName)
		}
		f.DisplayName = displayName
		return nil
	})
}

// MoveFolder moves a folder, with everything under it, to another parent.
func (s *Store) MoveFolder(name, destination string) (Folder, *Error) {
	return s.updateFolder(name, func(folders map[string]Folder, f *Folder) *Error {
		if !f.active() {
			return errorf(400, "FAILED_PRECONDITION", "%s is %s: undelete it first.", f.Name, f.State)
		}
		if e := s.parentActiveLocked(folders, destination); e != nil {
			return e
		}
		parent := folderParent(folders)
		if destination == f.Name || slices.Contains(Chain(destination, parent), f.Name) {
			return errorf(400, "FAILED_PRECONDITION", "A folder can't be moved into itself or into a folder under it.")
		}
		if FolderDepth(destination, parent)+height(folders, f.Name) > MaxFolderDepth {
			return errorf(400, "FAILED_PRECONDITION", "Folders can be at most %d levels deep: moving %s under %s would pass the limit.", MaxFolderDepth, f.Name, destination)
		}
		if siblingNamed(folders, destination, f.DisplayName, f.Name) {
			return duplicateName(f.DisplayName)
		}
		f.Parent = destination
		return nil
	})
}

// height is how many levels of active folders there are from name down,
// counting name.
func height(folders map[string]Folder, name string) int {
	best := 0
	for _, f := range folders {
		if f.Parent == name && f.active() {
			best = max(best, height(folders, f.Name))
		}
	}
	return best + 1
}

// DeleteFolder soft-deletes a folder with nothing in it: it becomes
// DELETE_REQUESTED, and UndeleteFolder brings it back.
func (s *Store) DeleteFolder(name string) (Folder, *Error) {
	return s.updateFolder(name, func(folders map[string]Folder, f *Folder) *Error {
		if !f.active() {
			return errorf(400, "FAILED_PRECONDITION", "%s is already %s.", f.Name, f.State)
		}
		for _, c := range folders {
			if c.Parent == f.Name && c.active() {
				return errorf(400, "FAILED_PRECONDITION", "The folder %s isn't empty: delete or move the folder %s (%s) first.", f.Name, c.Name, c.DisplayName)
			}
		}
		if s.projects != nil {
			if under := s.projects.Under(f.Name); len(under) > 0 {
				return errorf(400, "FAILED_PRECONDITION", "The folder %s isn't empty: delete or move the project %s first.", f.Name, under[0])
			}
		}
		f.State, f.DeleteTime = "DELETE_REQUESTED", s.stamp()
		return nil
	})
}

// UndeleteFolder brings back a folder that is DELETE_REQUESTED.
func (s *Store) UndeleteFolder(name string) (Folder, *Error) {
	return s.updateFolder(name, func(folders map[string]Folder, f *Folder) *Error {
		if f.active() {
			return errorf(400, "FAILED_PRECONDITION", "%s isn't deleted.", f.Name)
		}
		if e := s.parentActiveLocked(folders, f.Parent); e != nil {
			return e
		}
		if siblingNamed(folders, f.Parent, f.DisplayName, f.Name) {
			return duplicateName(f.DisplayName)
		}
		f.State, f.DeleteTime = "ACTIVE", ""
		return nil
	})
}

// ---- Operations ----

// Operation stores and returns a finished long-running operation whose
// response is the given resource. typeURL is the response's @type.
func (s *Store) Operation(typeURL string, response any) (map[string]any, error) {
	data, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	res := map[string]any{}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	res["@type"] = typeURL
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	n, err := next(tx, "operation")
	if err != nil {
		return nil, err
	}
	op := map[string]any{"name": fmt.Sprintf("operations/%016x", 0x5eed00000000+n), "done": true, "response": res}
	spec, err := json.Marshal(op)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO hier_operations (name, spec) VALUES (?, ?)`, op["name"], string(spec)); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

// GetOperation returns an operation Operation stored.
func (s *Store) GetOperation(name string) (json.RawMessage, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	var spec string
	if db != nil {
		err = db.QueryRow(`SELECT spec FROM hier_operations WHERE name = ?`, name).Scan(&spec)
	}
	if db == nil || errors.Is(err, sql.ErrNoRows) {
		return nil, errorf(404, "NOT_FOUND", "Operation %s doesn't exist.", name)
	}
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	return json.RawMessage(spec), nil
}

// ---- What the IAM guard reads ----

// Ancestors returns the folders and organization above a project
// ("projects/ID") or a folder ("folders/1"), nearest first.
func (s *Store) Ancestors(resource string) []string {
	first := resource
	var chain []string
	if project, ok := strings.CutPrefix(resource, "projects/"); ok {
		if s.projects == nil {
			return nil
		}
		first = s.projects.Parent(project)
		if first == "" {
			return nil
		}
		chain = []string{first}
	}
	if !strings.HasPrefix(first, "folders/") {
		return chain
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil || db == nil {
		return chain
	}
	folders, err := loadFolders(db)
	if err != nil {
		return chain
	}
	return append(chain, Chain(first, folderParent(folders))...)
}

// Policy returns a folder's or the organization's IAM policy: empty when
// none was set.
func (s *Store) Policy(name string) *iampb.Policy {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil || db == nil {
		return &iampb.Policy{Version: 1}
	}
	p, err := iampolicy.Get(db, name, nil)
	if err != nil {
		return nil
	}
	return p
}

// Groups returns the emails (lower case) of the groups a principal such as
// "user:ana@example.com" belongs to, directly or through groups in groups.
func (s *Store) Groups(member string) []string {
	_, email, ok := strings.Cut(member, ":")
	if !ok || email == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil || db == nil {
		return nil
	}
	return Closure(email, func(m string) []string { return directGroups(db, m) })
}

// directGroups returns the emails of the groups that list member.
func directGroups(db *sql.DB, member string) []string {
	rows, err := db.Query(`SELECT g.email FROM identity_memberships m JOIN identity_groups g ON g.id = m.group_id WHERE m.member = ?`, strings.ToLower(member))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var email string
		if rows.Scan(&email) == nil {
			out = append(out, email)
		}
	}
	return out
}

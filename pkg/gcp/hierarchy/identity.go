package hierarchy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Cloud Identity groups. They are IAM principals: a binding that names
// group:EMAIL grants to everyone in the group, directly or through groups in
// it (see Closure).

// EntityKey names a group or a member by email.
type EntityKey struct {
	ID        string `json:"id"`
	Namespace string `json:"namespace,omitempty"`
}

// Group is a Cloud Identity group, as the v1 API writes it.
type Group struct {
	Name        string            `json:"name"`
	GroupKey    EntityKey         `json:"groupKey"`
	Parent      string            `json:"parent"`
	DisplayName string            `json:"displayName,omitempty"`
	Description string            `json:"description,omitempty"`
	CreateTime  string            `json:"createTime"`
	UpdateTime  string            `json:"updateTime"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// MembershipRole is a member's role in a group.
type MembershipRole struct {
	Name string `json:"name"`
}

// Membership is one member of a group.
type Membership struct {
	Name               string           `json:"name"`
	PreferredMemberKey EntityKey        `json:"preferredMemberKey"`
	Roles              []MembershipRole `json:"roles"`
	Type               string           `json:"type"`
	CreateTime         string           `json:"createTime"`
	UpdateTime         string           `json:"updateTime"`
}

// discussionForum is the label every group created through the API carries.
const discussionForum = "cloudidentity.googleapis.com/groups.discussion_forum"

func groupNotFound(name string) *Error {
	return errorf(404, "NOT_FOUND", "Group %s doesn't exist.", name)
}

func (s *Store) loadGroup(db *sql.DB, id string) (Group, *Error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM identity_groups WHERE id = ?`, id).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) {
		return Group{}, groupNotFound("groups/" + id)
	}
	var g Group
	if err == nil {
		err = json.Unmarshal([]byte(spec), &g)
	}
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	return g, nil
}

func saveGroup(db execer, g Group) error {
	data, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO identity_groups (id, email, spec) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET spec = excluded.spec`,
		strings.TrimPrefix(g.Name, "groups/"), strings.ToLower(g.GroupKey.ID), string(data))
	return err
}

// CreateGroup adds a group. g carries groupKey, parent, displayName,
// description and labels; the store sets the rest.
func (s *Store) CreateGroup(g Group) (Group, *Error) {
	email := strings.ToLower(strings.TrimSpace(g.GroupKey.ID))
	switch {
	case !strings.Contains(email, "@") || strings.ContainsAny(email, " /:") || strings.HasPrefix(email, "@") || strings.HasSuffix(email, "@"):
		return Group{}, errorf(400, "INVALID_ARGUMENT", "The group key %q isn't an email address.", g.GroupKey.ID)
	case !strings.HasPrefix(g.Parent, "customers/") || len(g.Parent) == len("customers/"):
		return Group{}, errorf(400, "INVALID_ARGUMENT", "The group's parent must be customers/ID, such as customers/%s.", s.customerOrExample())
	}
	if _, ok := g.Labels[discussionForum]; !ok {
		return Group{}, errorf(400, "INVALID_ARGUMENT", "The group's labels must include %s.", discussionForum)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	defer tx.Rollback()
	var taken int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM identity_groups WHERE email = ?`, email).Scan(&taken); err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	if taken > 0 {
		return Group{}, errorf(409, "ALREADY_EXISTS", "A group with the email %s already exists.", email)
	}
	n, err := next(tx, "group")
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	now := s.stamp()
	g.Name = fmt.Sprintf("groups/0%014x", 0x1b5a0e000000+n)
	g.GroupKey = EntityKey{ID: email}
	g.CreateTime, g.UpdateTime = now, now
	if err := saveGroup(tx, g); err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	if err := tx.Commit(); err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	return g, nil
}

func (s *Store) customerOrExample() string {
	if s.org.ID != "" {
		return s.CustomerID()
	}
	return "C0abc123"
}

// GetGroup returns the group named groups/ID.
func (s *Store) GetGroup(name string) (Group, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return Group{}, groupNotFound(name)
	}
	return s.loadGroup(db, strings.TrimPrefix(name, "groups/"))
}

// LookupGroup finds a group by email.
func (s *Store) LookupGroup(email string) (Group, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	var id string
	if db != nil {
		err = db.QueryRow(`SELECT id FROM identity_groups WHERE email = ?`, strings.ToLower(email)).Scan(&id)
	}
	if db == nil || errors.Is(err, sql.ErrNoRows) {
		return Group{}, errorf(404, "NOT_FOUND", "Group %s doesn't exist.", email)
	}
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	return s.loadGroup(db, id)
}

// ListGroups returns the groups under a customer, or all of them when parent
// is empty, ordered by email.
func (s *Store) ListGroups(parent string) ([]Group, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT spec FROM identity_groups ORDER BY email`)
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var spec string
		var g Group
		if err := rows.Scan(&spec); err != nil {
			return nil, errorf(500, "INTERNAL", "%v", err)
		}
		if err := json.Unmarshal([]byte(spec), &g); err != nil {
			return nil, errorf(500, "INTERNAL", "%v", err)
		}
		if parent == "" || g.Parent == parent {
			out = append(out, g)
		}
	}
	return out, nil
}

// UpdateGroup changes the fields of a group that mask names: displayName,
// description and labels.
func (s *Store) UpdateGroup(name string, in Group, mask []string) (Group, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return Group{}, groupNotFound(name)
	}
	g, e := s.loadGroup(db, strings.TrimPrefix(name, "groups/"))
	if e != nil {
		return Group{}, e
	}
	for _, field := range mask {
		switch field {
		case "displayName":
			g.DisplayName = in.DisplayName
		case "description":
			g.Description = in.Description
		case "labels":
			g.Labels = in.Labels
		default:
			return Group{}, errorf(400, "INVALID_ARGUMENT", "The field %q can't be updated: use displayName, description or labels.", field)
		}
	}
	if _, ok := g.Labels[discussionForum]; !ok {
		return Group{}, errorf(400, "INVALID_ARGUMENT", "The group's labels must include %s.", discussionForum)
	}
	g.UpdateTime = s.stamp()
	if err := saveGroup(db, g); err != nil {
		return Group{}, errorf(500, "INTERNAL", "%v", err)
	}
	return g, nil
}

// DeleteGroup removes a group, its memberships, and its place as a member of
// other groups.
func (s *Store) DeleteGroup(name string) *Error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return groupNotFound(name)
	}
	g, e := s.loadGroup(db, strings.TrimPrefix(name, "groups/"))
	if e != nil {
		return e
	}
	tx, err := db.Begin()
	if err != nil {
		return errorf(500, "INTERNAL", "%v", err)
	}
	defer tx.Rollback()
	id := strings.TrimPrefix(g.Name, "groups/")
	for _, q := range []string{
		`DELETE FROM identity_memberships WHERE group_id = ?`,
		`DELETE FROM identity_groups WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return errorf(500, "INTERNAL", "%v", err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM identity_memberships WHERE member = ?`, strings.ToLower(g.GroupKey.ID)); err != nil {
		return errorf(500, "INTERNAL", "%v", err)
	}
	if err := tx.Commit(); err != nil {
		return errorf(500, "INTERNAL", "%v", err)
	}
	return nil
}

func memberType(tx interface {
	QueryRow(string, ...any) *sql.Row
}, email string) string {
	var n int
	if tx.QueryRow(`SELECT COUNT(*) FROM identity_groups WHERE email = ?`, email).Scan(&n); n > 0 {
		return "GROUP"
	}
	if strings.HasSuffix(email, ".gserviceaccount.com") {
		return "SERVICE_ACCOUNT"
	}
	return "USER"
}

var membershipRoles = []string{"MEMBER", "MANAGER", "OWNER"}

// CreateMembership adds a member (a user, service account or group email)
// to a group. With no roles the member gets MEMBER.
func (s *Store) CreateMembership(group string, member EntityKey, roles []MembershipRole) (Membership, *Error) {
	email := strings.ToLower(strings.TrimSpace(member.ID))
	if !strings.Contains(email, "@") || strings.ContainsAny(email, " /:") {
		return Membership{}, errorf(400, "INVALID_ARGUMENT", "The member key %q isn't an email address.", member.ID)
	}
	if len(roles) == 0 {
		roles = []MembershipRole{{Name: "MEMBER"}}
	}
	if !slices.ContainsFunc(roles, func(r MembershipRole) bool { return r.Name == "MEMBER" }) {
		return Membership{}, errorf(400, "INVALID_ARGUMENT", "A membership must have the MEMBER role.")
	}
	for _, r := range roles {
		if !slices.Contains(membershipRoles, r.Name) {
			return Membership{}, errorf(400, "INVALID_ARGUMENT", "Unknown membership role %q: use MEMBER, MANAGER or OWNER.", r.Name)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return Membership{}, groupNotFound(group)
	}
	g, e := s.loadGroup(db, strings.TrimPrefix(group, "groups/"))
	if e != nil {
		return Membership{}, e
	}
	tx, err := db.Begin()
	if err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	defer tx.Rollback()
	gid := strings.TrimPrefix(g.Name, "groups/")
	var taken int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM identity_memberships WHERE group_id = ? AND member = ?`, gid, email).Scan(&taken); err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	if taken > 0 {
		return Membership{}, errorf(409, "ALREADY_EXISTS", "%s is already a member of %s.", email, g.GroupKey.ID)
	}
	n, err := next(tx, "membership")
	if err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	now := s.stamp()
	id := fmt.Sprintf("1%014x", 0x2c6b1f000000+n)
	m := Membership{Name: g.Name + "/memberships/" + id, PreferredMemberKey: EntityKey{ID: email}, Roles: roles,
		Type: memberType(tx, email), CreateTime: now, UpdateTime: now}
	data, err := json.Marshal(m)
	if err == nil {
		_, err = tx.Exec(`INSERT INTO identity_memberships (id, group_id, member, spec) VALUES (?, ?, ?, ?)`, id, gid, email, string(data))
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	return m, nil
}

// splitMembership turns groups/G/memberships/M into its two IDs.
func splitMembership(name string) (group, id string, ok bool) {
	parts := strings.Split(name, "/")
	if len(parts) != 4 || parts[0] != "groups" || parts[2] != "memberships" || parts[1] == "" || parts[3] == "" {
		return "", "", false
	}
	return parts[1], parts[3], true
}

// GetMembership returns the membership named groups/G/memberships/M.
func (s *Store) GetMembership(name string) (Membership, *Error) {
	group, id, ok := splitMembership(name)
	if !ok {
		return Membership{}, errorf(400, "INVALID_ARGUMENT", "Invalid membership name %q.", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	var spec string
	if db != nil {
		err = db.QueryRow(`SELECT spec FROM identity_memberships WHERE id = ? AND group_id = ?`, id, group).Scan(&spec)
	}
	if db == nil || errors.Is(err, sql.ErrNoRows) {
		return Membership{}, errorf(404, "NOT_FOUND", "Membership %s doesn't exist.", name)
	}
	var m Membership
	if err == nil {
		err = json.Unmarshal([]byte(spec), &m)
	}
	if err != nil {
		return Membership{}, errorf(500, "INTERNAL", "%v", err)
	}
	return m, nil
}

// ListMemberships returns a group's members, ordered by email.
func (s *Store) ListMemberships(group string) ([]Membership, *Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.existingLocked()
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	if db == nil {
		return nil, groupNotFound(group)
	}
	if _, e := s.loadGroup(db, strings.TrimPrefix(group, "groups/")); e != nil {
		return nil, e
	}
	rows, err := db.Query(`SELECT spec FROM identity_memberships WHERE group_id = ? ORDER BY member`, strings.TrimPrefix(group, "groups/"))
	if err != nil {
		return nil, errorf(500, "INTERNAL", "%v", err)
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		var spec string
		var m Membership
		if err := rows.Scan(&spec); err != nil {
			return nil, errorf(500, "INTERNAL", "%v", err)
		}
		if err := json.Unmarshal([]byte(spec), &m); err != nil {
			return nil, errorf(500, "INTERNAL", "%v", err)
		}
		out = append(out, m)
	}
	return out, nil
}

// LookupMembership finds a member of a group by email.
func (s *Store) LookupMembership(group, email string) (Membership, *Error) {
	ms, e := s.ListMemberships(group)
	if e != nil {
		return Membership{}, e
	}
	for _, m := range ms {
		if strings.EqualFold(m.PreferredMemberKey.ID, email) {
			return m, nil
		}
	}
	return Membership{}, errorf(404, "NOT_FOUND", "%s isn't a member of %s.", email, group)
}

// DeleteMembership removes a member from a group.
func (s *Store) DeleteMembership(name string) *Error {
	if _, e := s.GetMembership(name); e != nil {
		return e
	}
	group, id, _ := splitMembership(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err == nil {
		_, err = db.Exec(`DELETE FROM identity_memberships WHERE id = ? AND group_id = ?`, id, group)
	}
	if err != nil {
		return errorf(500, "INTERNAL", "%v", err)
	}
	return nil
}

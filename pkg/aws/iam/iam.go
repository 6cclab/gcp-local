// Package iam emulates AWS IAM (awsQuery): users, groups, roles, managed and
// inline policies, instance profiles, access keys and OIDC providers. IAM is
// global, with an independent store per account.
//
// Each entity is one row holding a JSON record of the entity and its
// relations (a role's attached and inline policies, a user's groups and
// keys), so an operation is one read-modify-write in a transaction.
package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// XMLNS is IAM's awsQuery namespace.
const XMLNS = "https://iam.amazonaws.com/doc/2010-05-08/"

// Entity kinds, as stored.
const (
	kindUser    = "user"
	kindGroup   = "group"
	kindRole    = "role"
	kindPolicy  = "policy"
	kindProfile = "instance-profile"
	kindOIDC    = "oidc-provider"
	kindMFA     = "mfa-device"
	kindAccount = "account" // one row: aliases and the password policy
)

var steps = []string{
	`CREATE TABLE iam_entities (
		kind TEXT NOT NULL,
		name TEXT NOT NULL COLLATE NOCASE,
		data TEXT NOT NULL,
		PRIMARY KEY (kind, name)
	)`,
}

// Service is IAM.
type Service struct {
	localOIDCIssuer func(string) bool
	dbs             *awslocal.DBs
	creds           *awslocal.Credentials
	now             func() time.Time
	table           *protocol.Table
}

// Open opens IAM's state. creds records the access keys IAM issues, so
// requests signed with them act as their user.
func Open(stateDir string, creds *awslocal.Credentials, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "iam", steps), creds: creds, now: now, table: protocol.NewTable("iam")}
	s.registerUsers()
	s.registerGroups()
	s.registerRoles()
	s.registerPolicies()
	s.registerProfiles()
	s.registerOIDC()
	s.registerMFA()
	s.registerAccount()
	s.registerSimulation()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is IAM's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves IAM over awsQuery.
func (s *Service) Handler() http.Handler { return protocol.QueryHandler(s.table, XMLNS) }

// RoleID returns a role's id, for STS's assumed-role ids.
func (s *Service) RoleID(ctx context.Context, account, name string) (string, bool) {
	db, err := s.dbs.For(account)
	if err != nil {
		return "", false
	}
	var r roleRec
	if err := getIn(ctx, db, kindRole, name, &r); err != nil {
		return "", false
	}
	return r.Role.RoleId, true
}

// tx runs f in a transaction on the caller's account database.
func (s *Service) tx(ctx context.Context, f func(tx *sql.Tx, c protocol.Caller) error) error {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx, c); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

var kindTitles = map[string]string{
	kindUser: "user", kindGroup: "group", kindRole: "role", kindPolicy: "policy",
	kindProfile: "instance profile", kindOIDC: "OpenIDConnect provider", kindMFA: "VirtualMFADevice",
}

func noSuch(kind, name string) error {
	return protocol.NotFound("NoSuchEntity", "The %s with name %s cannot be found.", kindTitles[kind], name)
}

func getIn(ctx context.Context, q querier, kind, name string, v any) error {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM iam_entities WHERE kind = ? AND name = ?`, kind, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return noSuch(kind, name)
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(data), v)
}

func exists(ctx context.Context, tx *sql.Tx, kind, name string) bool {
	var one int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM iam_entities WHERE kind = ? AND name = ?`, kind, name).Scan(&one) == nil
}

func put(ctx context.Context, tx *sql.Tx, kind, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO iam_entities (kind, name, data) VALUES (?, ?, ?)`, kind, name, string(data))
	return err
}

func insert(ctx context.Context, tx *sql.Tx, kind, name string, v any) error {
	if exists(ctx, tx, kind, name) {
		return protocol.Conflict("EntityAlreadyExists", "The %s with name %s already exists.", kindTitles[kind], name)
	}
	return put(ctx, tx, kind, name, v)
}

func remove(ctx context.Context, tx *sql.Tx, kind, name string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM iam_entities WHERE kind = ? AND name = ?`, kind, name)
	return err
}

// all returns every entity of a kind, sorted by name.
func all[T any](ctx context.Context, q querier, kind string) ([]T, error) {
	rows, err := q.QueryContext(ctx, `SELECT data FROM iam_entities WHERE kind = ? ORDER BY name COLLATE NOCASE`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var v T
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// update reads an entity, lets f change it, and writes it back.
func update[T any](s *Service, ctx context.Context, kind, name string, f func(*T, *sql.Tx, protocol.Caller) error) error {
	return s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		var v T
		if err := getIn(ctx, tx, kind, name, &v); err != nil {
			return err
		}
		if err := f(&v, tx, c); err != nil {
			return err
		}
		return put(ctx, tx, kind, name, &v)
	})
}

// read gets one entity from the caller's account.
func read[T any](s *Service, ctx context.Context, kind, name string) (*T, protocol.Caller, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, c, err
	}
	var v T
	if err := getIn(ctx, db, kind, name, &v); err != nil {
		return nil, c, err
	}
	return &v, c, nil
}

// list gets every entity of a kind from the caller's account.
func list[T any](s *Service, ctx context.Context, kind string) ([]T, protocol.Caller, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, c, err
	}
	v, err := all[T](ctx, db, kind)
	return v, c, err
}

// Tag is an IAM tag.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

func addTags(tags []Tag, add []Tag) ([]Tag, error) {
	for _, t := range add {
		if t.Key == "" {
			return nil, protocol.Invalid("A tag key can't be empty.")
		}
		i := slices.IndexFunc(tags, func(x Tag) bool { return x.Key == t.Key })
		if i >= 0 {
			tags[i] = t
		} else {
			tags = append(tags, t)
		}
	}
	if len(tags) > 50 {
		return nil, protocol.Errorf(http.StatusConflict, "LimitExceeded", "An IAM resource can have at most 50 tags.")
	}
	return tags, nil
}

func removeTags(tags []Tag, keys []string) []Tag {
	return slices.DeleteFunc(tags, func(t Tag) bool { return slices.Contains(keys, t.Key) })
}

// Paging: Marker is the index of the next item, MaxItems defaults to 100.
type pageIn struct {
	Marker   string `json:"Marker"`
	MaxItems int    `json:"MaxItems"`
}

type pageOut struct {
	IsTruncated bool   `json:"IsTruncated"`
	Marker      string `json:"Marker,omitempty"`
}

func page[T any](items []T, in pageIn) ([]T, pageOut, error) {
	start := 0
	if in.Marker != "" {
		n, err := strconv.Atoi(in.Marker)
		if err != nil || n < 0 || n > len(items) {
			return nil, pageOut{}, protocol.Invalid("Marker %q isn't one aws-local returned.", in.Marker)
		}
		start = n
	}
	max := in.MaxItems
	if max <= 0 {
		max = 100
	}
	if max > 1000 {
		return nil, pageOut{}, protocol.Invalid("MaxItems must be at most 1000.")
	}
	end := min(start+max, len(items))
	out := items[start:end]
	if out == nil {
		out = []T{}
	}
	if end < len(items) {
		return out, pageOut{IsTruncated: true, Marker: strconv.Itoa(end)}, nil
	}
	return out, pageOut{}, nil
}

var namePattern = regexp.MustCompile(`^[\w+=,.@-]+$`)

func checkName(what, name string, max int) error {
	if name == "" || len(name) > max || !namePattern.MatchString(name) {
		return protocol.Invalid("%s must be 1 to %d letters, digits or +=,.@_- characters, not %q.", what, max, name)
	}
	return nil
}

func checkPath(path string) (string, error) {
	if path == "" {
		return "/", nil
	}
	if !strings.HasPrefix(path, "/") || !strings.HasSuffix(path, "/") || len(path) > 512 {
		return "", protocol.Invalid("Path must start and end with /, like /team/, not %q.", path)
	}
	return path, nil
}

func checkDocument(doc string) error {
	if doc == "" {
		return protocol.Errorf(http.StatusBadRequest, "MalformedPolicyDocument", "The policy document is empty.")
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		return protocol.Errorf(http.StatusBadRequest, "MalformedPolicyDocument", "The policy document isn't valid JSON: %v", err)
	}
	return nil
}

// encodeDoc is how IAM returns policy documents: percent-encoded JSON
// (RFC 3986, so a space is %20, which every SDK's decoder reads).
func encodeDoc(doc string) string {
	if doc == "" {
		return ""
	}
	return strings.ReplaceAll(url.QueryEscape(doc), "+", "%20")
}

func arn(account, kind, path, name string) string {
	return fmt.Sprintf("arn:aws:iam::%s:%s%s%s", account, kind, path, name)
}

// pathPrefixed keeps the entities whose path starts with prefix.
func pathPrefixed[T any](items []T, prefix string, path func(T) string) []T {
	if prefix == "" || prefix == "/" {
		return items
	}
	var out []T
	for _, it := range items {
		if strings.HasPrefix(path(it), prefix) {
			out = append(out, it)
		}
	}
	return out
}

func deleteConflict(format string, args ...any) error {
	return protocol.Conflict("DeleteConflict", format, args...)
}

// inlinePolicies is a role's, user's or group's inline policies by name.
type inlinePolicies map[string]string

func (p inlinePolicies) names() []string {
	names := make([]string, 0, len(p))
	for n := range p {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s *Service) stamp() protocol.Time { return protocol.At(s.now().Truncate(time.Second)) }

// Package servicediscovery emulates AWS Cloud Map (awsJson 1.1 and Smithy RPC
// v2 CBOR, target prefix and service name "Route53AutoNaming_v20170314"): namespaces, services, instances and the
// DiscoverInstances API.
//
// Operations that return an OperationId complete at once: GetOperation
// reports SUCCESS. A private or public DNS namespace has a Route 53 hosted
// zone, and the A and SRV records of a service's instances are kept in it,
// when a DNS hook is set (SetDNS). Route 53 health checks aren't run: an
// instance of a service with a HealthCheckConfig reports HEALTHY, and only
// UpdateInstanceCustomHealthStatus changes the health of an instance of a
// service with a HealthCheckCustomConfig.
package servicediscovery

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// TargetPrefix is Cloud Map's X-Amz-Target prefix.
const TargetPrefix = "Route53AutoNaming_v20170314"

var steps = []string{
	`CREATE TABLE sd_objects (
		region TEXT NOT NULL,
		kind TEXT NOT NULL,
		id TEXT NOT NULL,
		parent TEXT NOT NULL,
		data BLOB NOT NULL,
		PRIMARY KEY (region, kind, id)
	)`,
}

const (
	kindNamespace = "namespace"
	kindService   = "service"
	kindInstance  = "instance"
	kindOperation = "operation"
)

// Service is Cloud Map.
type Service struct {
	dbs   *awslocal.DBs
	now   func() time.Time
	table *protocol.Table
	mu    sync.Mutex
	dns   DNS
}

// Open opens Cloud Map's state.
func Open(stateDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "servicediscovery", steps), now: now, table: protocol.NewTable("servicediscovery")}
	s.registerNamespaces()
	s.registerServices()
	s.registerInstances()
	s.registerDiscovery()
	s.registerTags()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is Cloud Map's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves Cloud Map over awsJson 1.1 and Smithy RPC v2 CBOR, which
// recent SDKs use.
func (s *Service) Handler() http.Handler {
	js := protocol.JSONHandler(s.table, TargetPrefix, "1.1")
	rpc := protocol.RPCv2CBORHandler(s.table, TargetPrefix)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Smithy-Protocol") == "rpc-v2-cbor" {
			rpc.ServeHTTP(w, r)
			return
		}
		js.ServeHTTP(w, r)
	})
}

// SetDNS sets where the hosted zones and records of DNS namespaces go.
func (s *Service) SetDNS(dns DNS) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dns = dns
}

// Errors.

func sderr(code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalid(format string, args ...any) *protocol.Error {
	return sderr("InvalidInput", format, args...)
}

func errNamespaceNotFound() *protocol.Error {
	return sderr("NamespaceNotFound", "The namespace doesn't exist.")
}

func errServiceNotFound() *protocol.Error {
	return sderr("ServiceNotFound", "No service exists with the specified ID.")
}

func errInstanceNotFound() *protocol.Error {
	return sderr("InstanceNotFound", "No instance exists with the specified ID, or the instance was recently registered, and information about the instance hasn't propagated yet.")
}

// IDs and ARNs.

const idChars = "abcdefghijklmnopqrstuvwxyz0123456789"

func randomString(n int, chars string) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

func newID(prefix string) string { return prefix + randomString(16, idChars) }

// newOperationID looks like AWS's: 32 characters, a dash, 8 more.
func newOperationID() string {
	return randomString(32, idChars) + "-" + randomString(8, idChars)
}

func arnOf(c protocol.Caller, kind, id string) string {
	return awslocal.MakeARN("servicediscovery", c.Region, c.Account, kind+"/"+id)
}

// idOf takes a resource ID or its ARN and returns the ID. An ARN of another
// kind, account or region is a different resource, so it returns "".
func idOf(c protocol.Caller, kind, ref string) string {
	if !strings.HasPrefix(ref, "arn:") {
		return ref
	}
	a, err := awslocal.ParseARN(ref)
	if err != nil || a.Service != "servicediscovery" || a.Account != c.Account || a.Region != c.Region {
		return ""
	}
	id, ok := strings.CutPrefix(a.Resource, kind+"/")
	if !ok {
		return ""
	}
	return id
}

// Storage. Every operation holds s.mu, so a change reads and writes without
// a transaction.

type objects struct {
	db     *sql.DB
	region string
}

func (s *Service) objects(ctx context.Context) (objects, protocol.Caller, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	return objects{db, c.Region}, c, err
}

var errMissing = errors.New("missing")

func (o objects) get(ctx context.Context, kind, id string, into any) error {
	var data []byte
	err := o.db.QueryRowContext(ctx, `SELECT data FROM sd_objects WHERE region = ? AND kind = ? AND id = ?`, o.region, kind, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return errMissing
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

func (o objects) put(ctx context.Context, kind, id, parent string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = o.db.ExecContext(ctx, `INSERT OR REPLACE INTO sd_objects (region, kind, id, parent, data) VALUES (?, ?, ?, ?, ?)`, o.region, kind, id, parent, data)
	return err
}

func (o objects) del(ctx context.Context, kind, id string) error {
	_, err := o.db.ExecContext(ctx, `DELETE FROM sd_objects WHERE region = ? AND kind = ? AND id = ?`, o.region, kind, id)
	return err
}

// list returns the objects of a kind in ID order; parent "" means all.
func list[T any](ctx context.Context, o objects, kind, parent string) ([]T, error) {
	q, args := `SELECT data FROM sd_objects WHERE region = ? AND kind = ?`, []any{o.region, kind}
	if parent != "" {
		q, args = q+` AND parent = ?`, append(args, parent)
	}
	rows, err := o.db.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var v T
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Pages.

const defaultPage = 100

// paginate returns one page of items and the token for the next. The token is
// the offset, which is stable while the list isn't changed.
func paginate[T any](items []T, token string, max *int) ([]T, string, error) {
	start := 0
	if token != "" {
		raw, err := base64.StdEncoding.DecodeString(token)
		n, nerr := strconv.Atoi(string(raw))
		if err != nil || nerr != nil || n < 0 || n > len(items) {
			return nil, "", invalid("The NextToken isn't valid.")
		}
		start = n
	}
	size := defaultPage
	if max != nil {
		size = *max
		if size < 1 || size > 100 {
			return nil, "", invalid("MaxResults must be between 1 and 100.")
		}
	}
	end := min(start+size, len(items))
	next := ""
	if end < len(items) {
		next = base64.StdEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return items[start:end], next, nil
}

// Filters. A filter names what it tests, its values, and how to compare:
// EQ (the default), IN, BEGINS_WITH or BETWEEN.

type filter struct {
	Name      string
	Values    []string
	Condition string
}

// matches reports whether value passes the filter.
func (f filter) matches(value string) bool {
	switch f.Condition {
	case "", "EQ":
		return len(f.Values) > 0 && f.Values[0] == value
	case "IN":
		return slices.Contains(f.Values, value)
	case "BEGINS_WITH":
		return len(f.Values) > 0 && strings.HasPrefix(value, f.Values[0])
	case "BETWEEN":
		return len(f.Values) == 2 && value >= f.Values[0] && value <= f.Values[1]
	}
	return false
}

func checkFilter(f filter, names ...string) error {
	if !slices.Contains(names, f.Name) {
		return invalid("%q isn't a valid filter name here.", f.Name)
	}
	switch f.Condition {
	case "", "EQ":
	case "IN", "BEGINS_WITH", "BETWEEN":
	default:
		return invalid("%q isn't a valid filter condition.", f.Condition)
	}
	if len(f.Values) == 0 {
		return invalid("A filter needs at least one value.")
	}
	return nil
}

// Tags.

// Tag is a resource tag.
type Tag struct {
	Key   string
	Value string
}

const maxTags = 50

func mergeTags(have, add []Tag) ([]Tag, error) {
	out := slices.Clone(have)
	for _, t := range add {
		if i := slices.IndexFunc(out, func(x Tag) bool { return x.Key == t.Key }); i >= 0 {
			out[i] = t
		} else {
			out = append(out, t)
		}
	}
	if len(out) > maxTags {
		return nil, sderr("TooManyTagsException", "The request contains too many tags. A resource can have at most %d tags.", maxTags)
	}
	return out, nil
}

func fmtTime(t time.Time) protocol.Time { return protocol.At(t) }

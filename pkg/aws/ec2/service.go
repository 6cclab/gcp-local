// Package ec2 provides the local EC2 and VPC APIs.
package ec2

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
	"gcp-local/pkg/containers/vm"
)

type Options struct {
	CheckProfileRole func(context.Context, string) error
	Runtime          vm.Runtime
	Endpoint         func() string
	Profile          func(context.Context, string, string) (Profile, error)
	Credentials      func(context.Context, string, string, string) (Credentials, error)
}

type Profile struct{ Arn, ID, RoleName, RoleArn string }
type Credentials struct {
	AccessKeyID, SecretAccessKey, Token string
	Expiration                          time.Time
}

type Service struct {
	metricSink awslocal.MetricSink
	lastCPU    time.Time
	dbs        *awslocal.DBs
	now        func() time.Time
	table      *protocol.Table
	stateDir   string
	options    Options
	mu         sync.Mutex
	closed     bool
	restored   bool
	scopes     map[scope]bool
	guests     map[string]*guest
	consoles   map[string]*vm.Console
}

type scope struct{ account, region string }

func Open(stateDir string, now func() time.Time, options ...Options) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		stateDir: stateDir, now: now, table: protocol.NewTable("ec2"),
		dbs: awslocal.NewDBs(stateDir, "ec2", []string{`CREATE TABLE ec2_resources (
			region TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL, body BLOB NOT NULL,
			PRIMARY KEY(region, kind, id)
		)`}),
		scopes: make(map[scope]bool), guests: make(map[string]*guest), consoles: make(map[string]*vm.Console),
	}
	if len(options) != 0 {
		s.options = options[0]
	}
	s.registerVPC()
	s.registerInstances()
	s.registerInventory()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.EC2Handler(s.table) }

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var err error
	for id := range s.guests {
		err = errors.Join(err, s.stopGuest(id))
	}
	return errors.Join(err, s.dbs.Close())
}

type request struct {
	ctx context.Context
	*sql.Tx
	scope
	s *Service
}

func transact[T any](s *Service, sc scope, work func(request) (*T, error)) (*T, error) {
	db, err := s.dbs.For(sc.account)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r := request{Tx: tx, scope: sc, s: s}
	out, err := work(r)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func register[I, O any](s *Service, action string, handler func(request, *I) (*O, error)) {
	protocol.Register(s.table, action, func(ctx context.Context, in *I) (*O, error) {
		if dry, ok := any(in).(interface{ dryRun() bool }); ok && dry.dryRun() {
			return nil, fault("DryRunOperation", "Request would have succeeded, but DryRun flag is set.")
		}
		caller := protocol.CallerFrom(ctx)
		sc := scope{caller.Account, caller.Region}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil, errors.New("EC2 is closed")
		}
		if !s.scopes[sc] {
			if _, err := transact(s, sc, seed); err != nil {
				return nil, err
			}
			s.scopes[sc] = true
		}
		return transact(s, sc, func(r request) (*O, error) {
			r.ctx = ctx
			return handler(r, in)
		})
	})
}

type success struct {
	Return bool `json:"Return" ec2xml:"return"`
}

func done(err error) (*success, error) { return &success{true}, err }
func ptr[T any](v T) *T                { return &v }
func val[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}
func fallback[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

func fault(code, msg string, args ...any) error { return protocol.Errorf(400, code, msg, args...) }
func invalid(msg string, args ...any) error     { return fault("InvalidParameterValue", msg, args...) }
func dependency(msg string, args ...any) error  { return fault("DependencyViolation", msg, args...) }

func id(prefix string) string {
	b := make([]byte, 9)
	rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)[:17]
}

type resource struct{ kind, missing string }

var (
	vpcs        = resource{"vpc", "InvalidVpcID.NotFound"}
	subnets     = resource{"subnet", "InvalidSubnetID.NotFound"}
	groups      = resource{"security-group", "InvalidGroup.NotFound"}
	instances   = resource{"instance", "InvalidInstanceID.NotFound"}
	interfaces  = resource{"network-interface", "InvalidNetworkInterfaceID.NotFound"}
	volumes     = resource{"volume", "InvalidVolume.NotFound"}
	snapshots   = resource{"snapshot", "InvalidSnapshot.NotFound"}
	images      = resource{"image", "InvalidAMIID.NotFound"}
	keyPairs    = resource{"key-pair", "InvalidKeyPair.NotFound"}
	routeTables = resource{"route-table", "InvalidRouteTableID.NotFound"}
	gateways    = resource{"internet-gateway", "InvalidInternetGatewayID.NotFound"}
	nats        = resource{"natgateway", "NatGatewayNotFound"}
	addresses   = resource{"elastic-ip", "InvalidAllocationID.NotFound"}
	acls        = resource{"network-acl", "InvalidNetworkAclID.NotFound"}
	dhcps       = resource{"dhcp-options", "InvalidDhcpOptionID.NotFound"}
)

func (k resource) notFound(id string) error {
	return fault(k.missing, "The %s '%s' does not exist", k.kind, id)
}

func put(r request, k resource, id string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = r.Exec(`INSERT INTO ec2_resources VALUES(?,?,?,?) ON CONFLICT(region,kind,id) DO UPDATE SET body=excluded.body`, r.region, k.kind, id, body)
	return err
}
func get[T any](r request, k resource, id string) (T, error) {
	var body []byte
	var out T
	err := r.QueryRow(`SELECT body FROM ec2_resources WHERE region=? AND kind=? AND id=?`, r.region, k.kind, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return out, k.notFound(id)
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(body, &out)
	return out, err
}
func erase(r request, k resource, id string) error {
	_, err := r.Exec(`DELETE FROM ec2_resources WHERE region=? AND kind=? AND id=?`, r.region, k.kind, id)
	return err
}

type entry[T any] struct {
	id   string
	data T
}

func records[T any](r request, k resource) ([]entry[T], error) {
	rows, err := r.Query(`SELECT id,body FROM ec2_resources WHERE region=? AND kind=? ORDER BY id`, r.region, k.kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []entry[T]{}
	for rows.Next() {
		var e entry[T]
		var body []byte
		if err := rows.Scan(&e.id, &body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &e.data); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func tagged(specs []TagSpecification, kind string) []Tag {
	for _, spec := range specs {
		if spec.ResourceType == kind {
			return spec.Tags
		}
	}
	return nil
}

type fields map[string][]string

func matches(filters []Filter, tags []Tag, values fields) bool {
	for _, f := range filters {
		vs := values[f.Name]
		switch {
		case f.Name == "tag-key":
			for _, tag := range tags {
				vs = append(vs, tag.Key)
			}
		case strings.HasPrefix(f.Name, "tag:"):
			for _, tag := range tags {
				if tag.Key == strings.TrimPrefix(f.Name, "tag:") {
					vs = append(vs, tag.Value)
				}
			}
		}
		if !slices.ContainsFunc(f.Values, func(pattern string) bool {
			return slices.ContainsFunc(vs, func(v string) bool {
				// AWS glob stars can match a slash, unlike path.Match.
				matched, _ := path.Match(strings.ReplaceAll(pattern, "/", "\x01"), strings.ReplaceAll(v, "/", "\x01"))
				return matched
			})
		}) {
			return false
		}
	}
	return true
}

func selectRecords[T any](r request, k resource, ids []string, accept func(T) bool) ([]T, error) {
	result := []T{}
	if len(ids) > 0 {
		for _, id := range ids {
			item, err := get[T](r, k, id)
			if err != nil {
				return nil, err
			}
			if accept(item) {
				result = append(result, item)
			}
		}
		return result, nil
	}
	items, err := records[T](r, k)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if accept(item.data) {
			result = append(result, item.data)
		}
	}
	return result, nil
}

func stamp(t time.Time) protocol.Time { return protocol.At(t) }
func arn(r request, kind, id string) string {
	return fmt.Sprintf("arn:aws:ec2:%s:%s:%s/%s", r.region, r.account, kind, id)
}

// project copies fields with matching API member names between request and
// result shapes. The caller supplies server-generated fields separately.
func project[T any](source any) (T, error) {
	var out T
	body, err := json.Marshal(source)
	if err == nil {
		err = json.Unmarshal(body, &out)
	}
	return out, err
}

func isCode(err error, code string) bool {
	var e *protocol.Error
	return errors.As(err, &e) && e.Code == code
}

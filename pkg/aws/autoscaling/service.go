// Package autoscaling manages regional EC2 Auto Scaling groups.
package autoscaling

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const namespace = "http://autoscaling.amazonaws.com/doc/2011-01-01/"

type Options struct {
	RegisterTargets   awslocal.TargetRegistrar
	EC2               *ec2.Service
	CloudWatch        *protocol.Table
	Targets           *awslocal.Targets
	EnsureServiceRole func(context.Context) error
}

type Service struct {
	mu      sync.Mutex
	closed  bool
	dbs     *awslocal.DBs
	state   string
	now     func() time.Time
	table   *protocol.Table
	options Options
}

func Open(stateDir string, now func() time.Time, options ...Options) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{state: stateDir, now: now, table: protocol.NewTable("autoscaling"),
		dbs: awslocal.NewDBs(stateDir, "autoscaling", []string{`CREATE TABLE autoscaling_objects (
			region TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, body BLOB NOT NULL,
			PRIMARY KEY(region, kind, name)
		)`}),
	}
	if len(options) > 0 {
		s.options = options[0]
	}
	s.table.NamedEmptyResults = true
	s.registerGroups()
	s.registerInstances()
	s.registerPolicies()
	s.registerSchedules()
	s.registerHooks()
	s.registerRefresh()
	s.registerWarmPool()
	s.registerInventory()
	return s
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Handler() http.Handler  { return protocol.QueryHandler(s.table, namespace) }
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.dbs.Close()
}

type empty = struct{}
type request struct {
	context.Context
	protocol.Caller
	db         *sql.DB
	s          *Service
	deliveries *[]delivery
}

func register[I, O any](s *Service, name string, handler func(request, *I) (*O, error)) {
	protocol.Register(s.table, name, func(ctx context.Context, in *I) (*O, error) {
		var deliveries []delivery
		out, err := func() (*O, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			r, err := s.request(ctx, &deliveries)
			if err != nil {
				return nil, err
			}
			return handler(r, in)
		}()
		if err == nil {
			s.deliver(ctx, deliveries)
		}
		return out, err
	})
}

func (s *Service) request(ctx context.Context, deliveries *[]delivery) (request, error) {
	if s.closed {
		return request{}, errors.New("Auto Scaling is closed")
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	return request{Context: ctx, Caller: c, db: db, s: s, deliveries: deliveries}, err
}

func save(r request, kind, name string, in any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(r, `INSERT INTO autoscaling_objects VALUES (?,?,?,?) ON CONFLICT(region,kind,name) DO UPDATE SET body=excluded.body WHERE body!=excluded.body`, r.Region, kind, name, body)
	return err
}

func load[T any](r request, kind, name string) (*T, error) {
	var body []byte
	err := r.db.QueryRowContext(r, `SELECT body FROM autoscaling_objects WHERE region=? AND kind=? AND name=?`, r.Region, kind, name).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out T
	return &out, json.Unmarshal(body, &out)
}

func list[T any](r request, kind string) ([]T, error) {
	rows, err := r.db.QueryContext(r, `SELECT body FROM autoscaling_objects WHERE region=? AND kind=? ORDER BY name`, r.Region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var body []byte
		var item T
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func remove(r request, kind, name string) error {
	_, err := r.db.ExecContext(r, `DELETE FROM autoscaling_objects WHERE region=? AND kind=? AND name=?`, r.Region, kind, name)
	return err
}

func requireGroup(r request, name string) (*group, error) {
	g, err := load[group](r, "group", name)
	if err == nil && g == nil {
		err = invalid("AutoScalingGroup name not found - %s", name)
	}
	return g, err
}

func (g *group) save(r request) error {
	if err := save(r, "group", g.AutoScalingGroupName, g); err != nil {
		return err
	}
	var wanted []awslocal.TargetRegistration
	for _, group := range g.TargetGroupARNs {
		for _, id := range keys(g.Members) {
			if g.Members[id].LifecycleState == "InService" {
				wanted = append(wanted, awslocal.TargetRegistration{Group: group, ID: id})
			}
		}
	}
	g.registerTargets(r, wanted)
	return nil
}

func (g *group) registerTargets(r request, wanted []awslocal.TargetRegistration) {
	if r.s.options.RegisterTargets != nil && g.AutoScalingGroupARN != "" {
		if _, err := r.s.options.RegisterTargets(r, r.Caller, g.AutoScalingGroupARN, wanted); err != nil {
			log.Printf("Auto Scaling target registration for %s: %v", g.AutoScalingGroupName, err)
		}
	}
}
func (g *group) arn(r request, kind, name string) string {
	nameField := "scheduledActionName"
	if kind == "scalingPolicy" {
		nameField = "policyName"
	}
	return awslocal.MakeARN("autoscaling", r.Region, r.Account, kind+":"+uuid.NewString()+":autoScalingGroupName/"+g.AutoScalingGroupName+":"+nameField+"/"+name)
}

func invalid(msg string, args ...any) error {
	return protocol.Errorf(400, "ValidationError", msg, args...)
}
func duplicate(msg string, args ...any) error {
	return protocol.Errorf(400, "AlreadyExists", msg, args...)
}
func ptr[T any](v T) *T   { return &v }
func value[T any](p *T) T { return otherwise(p, *new(T)) }
func otherwise[T any](p *T, fallback T) T {
	if p != nil {
		return *p
	}
	return fallback
}

func copyFields(from, to any) error {
	body, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, to)
}

func matches(names []string, name string) bool {
	return len(names) == 0 || slices.Contains(names, name)
}

func keys[T any](items map[string]T) []string {
	names := make([]string, 0, len(items))
	for name := range items {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func page[T any](all []T, next string, limit *int) ([]T, string, error) {
	offset := 0
	if next != "" {
		var err error
		offset, err = strconv.Atoi(next)
		if err != nil || offset < 0 || offset > len(all) {
			return nil, "", protocol.Errorf(400, "InvalidNextToken", "Invalid NextToken")
		}
	}
	n := otherwise(limit, 50)
	if n < 1 || n > 100 {
		return nil, "", invalid("MaxRecords must be between 1 and 100")
	}
	end := min(offset+n, len(all))
	if end < len(all) {
		return all[offset:end], strconv.Itoa(end), nil
	}
	return all[offset:end], "", nil
}

func stamp(t time.Time) *protocol.Time { return protocol.TimePtr(t) }
func seconds(n int) time.Duration      { return time.Duration(n) * time.Second }

func (s *Service) Tick(ctx context.Context) {
	var deliveries []delivery
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return
		}
		accounts, err := awslocal.ListAccounts(s.state)
		if err != nil {
			log.Printf("Auto Scaling accounts: %v", err)
		}
		for _, account := range accounts {
			s.tickAccount(ctx, account, &deliveries)
		}
	}()
	s.deliver(ctx, deliveries)
}

func (s *Service) tickAccount(ctx context.Context, account string, deliveries *[]delivery) {
	db, err := s.dbs.For(account)
	if err != nil {
		log.Printf("Auto Scaling account %s: %v", account, err)
		return
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT region FROM autoscaling_objects WHERE kind='group' ORDER BY region`)
	if err != nil {
		log.Printf("Auto Scaling regions: %v", err)
		return
	}
	var regions []string
	for rows.Next() {
		var region string
		if err := rows.Scan(&region); err != nil {
			log.Printf("Auto Scaling region: %v", err)
			break
		}
		regions = append(regions, region)
	}
	rows.Close()
	for _, region := range regions {
		c := protocol.Caller{Account: account, Region: region}
		r := request{Context: protocol.WithCaller(ctx, c), Caller: c, db: db, s: s, deliveries: deliveries}
		groups, err := list[group](r, "group")
		if err != nil {
			log.Printf("Auto Scaling groups: %v", err)
			continue
		}
		for _, g := range groups {
			start := len(*deliveries)
			if err := g.tick(r); err != nil {
				*deliveries = (*deliveries)[:start]
				log.Printf("Auto Scaling group %s: %v", g.AutoScalingGroupName, err)
			}
		}
	}
}

type delivery struct {
	target  string
	message awslocal.Message
}

func (s *Service) deliver(ctx context.Context, deliveries []delivery) {
	if s.options.Targets == nil {
		return
	}
	for _, d := range deliveries {
		if err := s.options.Targets.Send(ctx, d.target, d.message); err != nil {
			log.Printf("Auto Scaling delivery to %s: %v", d.target, err)
		}
	}
}

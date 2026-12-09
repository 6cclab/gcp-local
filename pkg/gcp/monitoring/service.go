// Package monitoring emulates Cloud Monitoring: custom metrics written and
// read back as time series (filtered, aligned and reduced as Cloud
// Monitoring does), log-based metrics computed from Cloud Logging's
// entries, and the configuration Terraform manages: alert policies,
// notification channels, groups, uptime checks, services and SLOs,
// snoozes and dashboards.
package monitoring

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	scopepb "cloud.google.com/go/monitoring/metricsscope/apiv1/metricsscopepb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "monitoring"

var migrations = []string{`
CREATE TABLE monitoring_series (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	key      TEXT NOT NULL UNIQUE,
	type     TEXT NOT NULL,
	series   BLOB NOT NULL,
	last_end INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX monitoring_series_type ON monitoring_series (type);
CREATE TABLE monitoring_points (
	series INTEGER NOT NULL,
	end_ts INTEGER NOT NULL,
	point  BLOB NOT NULL,
	PRIMARY KEY (series, end_ts)
);
CREATE TABLE monitoring_config (
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	spec BLOB NOT NULL,
	PRIMARY KEY (kind, name)
);
`, incidentMigration, outboxMigration}

// retention is how long points are kept.
const retention = 6 * 7 * 24 * time.Hour

// LogMetrics is what reading log-based metrics needs from Cloud Logging.
type LogMetrics interface {
	ListLogMetrics(context.Context, *loggingpb.ListLogMetricsRequest) (*loggingpb.ListLogMetricsResponse, error)
	MetricSamples(project, name string, start, end time.Time) (*loggingpb.LogMetric, []logging.Sample, error)
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	// Logs gives log-based metrics; nil means there are none.
	Logs LogMetrics
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Entries is read by log match conditions; nil means they can't run.
	Entries LogEntries
	// LogWriter takes the log of incidents and notifications; nil means none.
	LogWriter logging.Writer
	// PubSub takes notifications for Pub/Sub channels; nil means none.
	PubSub Publisher
	// Client sends webhook notifications; nil means http.DefaultClient.
	Client *http.Client
	// EvalEvery is how often alert policies and uptime checks are run, by
	// the clock of the machine; zero means 10 seconds, negative means never
	// (tests call Tick).
	EvalEvery time.Duration
}

// Service is the Cloud Monitoring API.
type Service struct {
	monitoringpb.UnimplementedMetricServiceServer
	monitoringpb.UnimplementedAlertPolicyServiceServer
	monitoringpb.UnimplementedNotificationChannelServiceServer
	monitoringpb.UnimplementedUptimeCheckServiceServer
	monitoringpb.UnimplementedGroupServiceServer
	monitoringpb.UnimplementedServiceMonitoringServiceServer
	monitoringpb.UnimplementedSnoozeServiceServer
	monitoringpb.UnimplementedQueryServiceServer
	scopepb.UnimplementedMetricsScopesServer
	dashboardpb.UnimplementedDashboardsServiceServer

	stateDir string
	opts     Options

	mu     sync.Mutex
	dbs    map[string]*sql.DB
	purged map[string]time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// tickMu serialises passes, and guards what only a pass uses.
	tickMu         sync.Mutex
	lastRun        map[string]time.Time // uptime checks, when they last ran
	logRead        map[string]*logRead  // log match conditions, how far they've read
	warnMu         sync.Mutex
	warned         map[string]bool
	samplers       []func() []gcplocal.ServiceMetric
	uptimeResolver UptimeResolver
}

// Open opens the service.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.EvalEvery == 0 {
		opts.EvalEvery = 10 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{stateDir: stateDir, opts: opts, dbs: map[string]*sql.DB{}, purged: map[string]time.Time{},
		ctx: ctx, cancel: cancel, lastRun: map[string]time.Time{}, logRead: map[string]*logRead{}, warned: map[string]bool{}}
	if opts.EvalEvery > 0 {
		s.wg.Add(1)
		go s.loop()
	}
	return s, nil
}

// Close closes the databases.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	s.tickMu.Lock() // a pass in flight finishes first
	s.tickMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API: gRPC, and REST under /v3/ (and /v1/ for
// dashboards).
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	monitoringpb.RegisterMetricServiceServer(g, s)
	monitoringpb.RegisterAlertPolicyServiceServer(g, s)
	monitoringpb.RegisterNotificationChannelServiceServer(g, s)
	monitoringpb.RegisterUptimeCheckServiceServer(g, s)
	monitoringpb.RegisterGroupServiceServer(g, s)
	monitoringpb.RegisterServiceMonitoringServiceServer(g, s)
	monitoringpb.RegisterSnoozeServiceServer(g, s)
	monitoringpb.RegisterQueryServiceServer(g, s)
	scopepb.RegisterMetricsScopesServer(g, s)
	dashboardpb.RegisterDashboardsServiceServer(g, s)
	r := &rest.Handler{}
	for _, sd := range serviceDescriptors() {
		if err := r.Register(sd, s); err != nil {
			return nil, err
		}
	}
	mux := rest.Mux(g, r)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if path, ok := strings.CutPrefix(req.URL.Path, "/v1/projects/"); ok {
			if project, method, ok := strings.Cut(path, prometheusPath); ok && !strings.Contains(project, "/") {
				s.prometheusHTTP(w, req, project, method)
				return
			}
		}
		mux.ServeHTTP(w, req)
	}), nil
}

// serviceDescriptors are the APIs served over REST.
func serviceDescriptors() []protoreflect.ServiceDescriptor {
	return []protoreflect.ServiceDescriptor{
		scopepb.File_google_monitoring_metricsscope_v1_metrics_scopes_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_query_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_metric_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_alert_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_notification_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_uptime_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_group_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_service_service_proto.Services().Get(0),
		monitoringpb.File_google_monitoring_v3_snooze_service_proto.Services().Get(0),
		dashboardpb.File_google_monitoring_dashboard_v1_dashboards_service_proto.Services().Get(0),
	}
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// ---- Config storage ----

// Kinds of config, as stored.
const (
	kindDescriptor = "descriptor"
	kindAuto       = "auto-descriptor" // marks a descriptor made by a write
	kindPolicy     = "alert-policy"
	kindChannel    = "channel"
	kindGroup      = "group"
	kindUptime     = "uptime-check"
	kindService    = "service"
	kindSLO        = "slo"
	kindSnooze     = "snooze"
	kindDashboard  = "dashboard"
)

func (s *Service) getLocked(project, kind, name string, m proto.Message) (bool, error) {
	db, err := s.db(project)
	if err != nil {
		return false, err
	}
	var spec []byte
	err = db.QueryRow(`SELECT spec FROM monitoring_config WHERE kind = ? AND name = ?`, kind, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, proto.Unmarshal(spec, m)
}

func (s *Service) putLocked(project, kind, name string, m proto.Message) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	spec, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO monitoring_config (kind, name, spec) VALUES (?, ?, ?)
		ON CONFLICT (kind, name) DO UPDATE SET spec = excluded.spec`, kind, name, spec)
	return err
}

func (s *Service) deleteLocked(project, kind, name string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM monitoring_config WHERE kind = ? AND name = ?`, kind, name)
	return err
}

// listLocked returns a kind's configs whose names start with prefix, in
// name order.
func listLocked[T proto.Message](s *Service, project, kind, prefix string, mk func() T) ([]T, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM monitoring_config WHERE kind = ? AND name >= ? AND name < ? ORDER BY name`, kind, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var spec []byte
		rows.Scan(&spec)
		m := mk()
		if err := proto.Unmarshal(spec, m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// numericID is an ID as Cloud Monitoring makes them for alert policies,
// channels and groups: a long decimal number.
func numericID() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(9e18))
	return new(big.Int).Add(n, big.NewInt(1e18)).String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

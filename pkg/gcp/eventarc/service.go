// Package eventarc routes local service and channel events as CloudEvents.
package eventarc

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/eventarc/publishing/apiv1/publishingpb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"github.com/6cclab/stackyard/pkg/gcp/eventpattern"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
)

const migrationKey = "eventarc"

var migrations = []string{`
CREATE TABLE eventarc_triggers (
	name   TEXT PRIMARY KEY,
	spec   TEXT NOT NULL,
	wiring TEXT NOT NULL
);
` + lro.Schema("eventarc_operations"), `CREATE TABLE eventarc_channels (name TEXT PRIMARY KEY, spec BLOB NOT NULL);`}

// pushPath is where triggers' subscriptions push, followed by the trigger's
// name.
const pushPath = "/_gcp-local/eventarc/"

// firestorePath is where Firestore posts a Firestore trigger's events,
// followed by the trigger's name.
const firestorePath = "/_gcp-local/eventarc-firestore/"

// maxEvent caps an event's body, as Pub/Sub caps a message.
const maxEvent = 10 << 20

// wiring is what a trigger set up, so it can be removed: Pub/Sub and Cloud
// Storage triggers have a transport, Firestore triggers an ID in the
// emulator's trigger registry.
type wiring struct {
	events.Wiring
	Firestore string `json:"firestore,omitempty"`
}

// Firestore is what Firestore triggers need: the emulator's trigger
// registry, which posts each matching change to the trigger's target.
type Firestore interface {
	SetTrigger(project, id string, t firestore.Trigger) error
	RemoveTrigger(project, id string) error
}

// Run is what delivering to Cloud Run needs: the service, for its URL.
type Run interface {
	GetService(context.Context, *runpb.GetServiceRequest) (*runpb.Service, error)
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	// ManagedIngress authenticates pushes to function-owned triggers.
	ManagedIngress func(*http.Request) bool
	// Function delivers a CloudEvent to a managed function and returns its HTTP status.
	Function func(context.Context, string, string, string, http.Header, []byte) int
	// BaseURL is the Eventarc port's URL, where subscriptions push.
	BaseURL string
	Events  events.Plumbing
	// Firestore sets up Firestore triggers; nil means they can't be used.
	Firestore Firestore
	// Run validates Cloud Run destinations and gives their URLs; nil means
	// they can't be used.
	Run        Run
	Executions Executions
	Functions  Functions
	Clusters   Clusters
	// Client delivers events; nil means a plain HTTP client.
	Client *http.Client
	// WrapAPI wraps the Admin API, which gcp-local guards when it enforces
	// IAM; the endpoints events are pushed to aren't wrapped. Nil leaves the
	// API as it is.
	WrapAPI func(http.Handler) http.Handler
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Service is the Eventarc API and the trigger's delivery endpoint.
type Service struct {
	eventarcpb.UnimplementedEventarcServer
	publishingpb.UnimplementedPublisherServer
	*lro.Store

	stateDir string
	opts     Options

	mu  sync.Mutex
	dbs map[string]*sql.DB
	// sent records each trigger's deliveries since start, by trigger name,
	// so the console can show whether a trigger fired.
	sent map[string]sentRecord
}

// sentRecord is a trigger's deliveries: how many, and the last one's time
// and answer (0 when the destination couldn't be reached).
type sentRecord struct {
	Count int
	Last  time.Time
	Code  int
}

// Open opens the service.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Timeout: 10 * time.Minute}
	}
	s := &Service{stateDir: stateDir, opts: opts, dbs: map[string]*sql.DB{}, sent: map[string]sentRecord{}}
	s.Store = &lro.Store{Table: "eventarc_operations", Lock: &s.mu, DB: s.db}
	return s, nil
}

// Close closes the databases.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Handler serves the API (gRPC, and REST under /v1/) and the endpoint
// triggers' subscriptions push to.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	eventarcpb.RegisterEventarcServer(g, s)
	publishingpb.RegisterPublisherServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	r := &rest.Handler{}
	if err := r.Register(eventarcpb.File_google_cloud_eventarc_v1_eventarc_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	if err := r.Register(publishingpb.File_google_cloud_eventarc_publishing_v1_publisher_proto.Services().Get(0), s); err != nil {
		return nil, err
	}
	// Eventarc's service config routes operations under /v1/.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	if err := r.AddRule(ops.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}}, s.Store); err != nil {
		return nil, err
	}
	api := rest.Mux(g, r)
	if s.opts.WrapAPI != nil {
		api = s.opts.WrapAPI(api)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if name, ok := strings.CutPrefix(req.URL.Path, pushPath); ok && req.Method == http.MethodPost {
			s.serveEvent(w, req, name)
			return
		}
		if name, ok := strings.CutPrefix(req.URL.Path, firestorePath); ok && req.Method == http.MethodPost {
			s.serveFirestoreEvent(w, req, name)
			return
		}
		api.ServeHTTP(w, req)
	}), nil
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

func (s *Service) triggerLocked(n triggerName) (*sql.DB, *eventarcpb.Trigger, wiring, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, wiring{}, err
	}
	var spec, wiringJSON string
	err = db.QueryRow(`SELECT spec, wiring FROM eventarc_triggers WHERE name = ?`, n.String()).Scan(&spec, &wiringJSON)
	if err == sql.ErrNoRows {
		return db, nil, wiring{}, status.Errorf(codes.NotFound, "Trigger %s not found.", n.ID)
	}
	if err != nil {
		return nil, nil, wiring{}, err
	}
	t := &eventarcpb.Trigger{}
	if err := protojson.Unmarshal([]byte(spec), t); err != nil {
		return nil, nil, wiring{}, err
	}
	var w wiring
	json.Unmarshal([]byte(wiringJSON), &w)
	return db, t, w, nil
}

func saveTrigger(db *sql.DB, t *eventarcpb.Trigger, w wiring) error {
	spec, err := protojson.Marshal(t)
	if err != nil {
		return err
	}
	wiringJSON, _ := json.Marshal(w)
	_, err = db.Exec(`INSERT INTO eventarc_triggers (name, spec, wiring) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, wiring = excluded.wiring`, t.Name, string(spec), string(wiringJSON))
	return err
}

// operationLocked records a finished operation, as Terraform polls one.
func (s *Service) operationLocked(db *sql.DB, n triggerName, verb string, res proto.Message) (*longrunningpb.Operation, error) {
	return s.resourceOperation(db, n.Project, n.Location, n.String(), verb, res)
}

func (s *Service) resourceOperation(db *sql.DB, project, location, name, verb string, res proto.Message) (*longrunningpb.Operation, error) {
	md, _ := anypb.New(&eventarcpb.OperationMetadata{CreateTime: timestamppb.New(s.opts.Now()), EndTime: timestamppb.New(s.opts.Now()),
		Target: name, Verb: verb, ApiVersion: "v1"})
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/operation-" + randomID(), Metadata: md}
	if err := s.SaveLocked(db, op); err != nil {
		return nil, err
	}
	return op, s.FinishLocked(db, op, res, nil)
}

// prepareLocked checks a trigger and fills what Eventarc fills.
func (s *Service) prepareLocked(ctx context.Context, n triggerName, t *eventarcpb.Trigger, managed bool) (source, error) {
	src, err := sourceOf(t)
	if err != nil {
		return src, err
	}
	if src.Channel != "" {
		if _, err := s.channelLocked(src.Channel); err != nil {
			return src, err
		}
	}
	if managed {
		if s.opts.Function == nil || t.GetDestination().GetCloudFunction() == "" {
			return src, status.Error(codes.Unavailable, "Cloud Functions isn't running.")
		}
	} else if err := checkDestination(t, n.Location); err != nil {
		return src, err
	}
	if cr := t.GetDestination().GetCloudRun(); cr != nil {
		if s.opts.Run == nil {
			return src, status.Error(codes.Unavailable, "Cloud Run isn't running, so gcp-local can't deliver to it.")
		}
		if _, err := s.opts.Run.GetService(ctx, &runpb.GetServiceRequest{Name: "projects/" + n.Project + "/locations/" + cr.Region + "/services/" + cr.Service}); err != nil {
			return src, status.Errorf(codes.InvalidArgument, "The destination Cloud Run service %s in %s doesn't exist.", cr.Service, cr.Region)
		}
	}
	if t.ServiceAccount == "" {
		t.ServiceAccount = gcplocal.ProjectNumber(n.Project) + "-compute@developer.gserviceaccount.com"
	}
	switch {
	case src.Channel == "" && firestore.EventType(src.EventType):
		if t.EventDataContentType != "" && t.EventDataContentType != "application/protobuf" {
			return src, status.Error(codes.InvalidArgument, "Firestore events are delivered as application/protobuf; remove event_data_content_type or set it to that.")
		}
		t.EventDataContentType = "application/protobuf"
	case t.EventDataContentType == "":
		t.EventDataContentType = "application/json"
	}
	return src, nil
}

// connect sets up a trigger's transport and records it in the trigger.
func (s *Service) connect(n triggerName, t *eventarcpb.Trigger, src source) (wiring, error) {
	if src.Channel != "" || src.EventType == auditWritten {
		return wiring{}, nil
	}
	name := "eventarc-" + n.Location + "-" + n.ID + "-" + randomID()[:3]
	if firestore.EventType(src.EventType) {
		if s.opts.Firestore == nil {
			return wiring{}, status.Error(codes.Unavailable, "Firestore isn't running, so gcp-local can't deliver its events.")
		}
		ft := src.Firestore
		ft.Target = strings.TrimSuffix(s.opts.BaseURL, "/") + firestorePath + n.String()
		if err := s.opts.Firestore.SetTrigger(n.Project, name, ft); err != nil {
			return wiring{}, status.Errorf(codes.Internal, "Couldn't set up the Firestore trigger: %s", messageOf(err))
		}
		return wiring{Firestore: name}, nil
	}
	w, err := s.opts.Events.Connect(context.Background(), events.Source{
		Project: n.Project, EventType: src.EventType, Topic: src.Topic, Bucket: src.Bucket,
		Name:     name,
		Endpoint: strings.TrimSuffix(s.opts.BaseURL, "/") + pushPath + n.String(),
	})
	if err != nil {
		return wiring{}, err
	}
	t.Transport = &eventarcpb.Transport{Intermediary: &eventarcpb.Transport_Pubsub{Pubsub: &eventarcpb.Pubsub{Topic: w.Topic, Subscription: w.Subscription}}}
	return wiring{Wiring: w}, nil
}

// disconnect removes what connect set up.
func (s *Service) disconnect(n triggerName, w wiring) {
	if w.Firestore != "" && s.opts.Firestore != nil {
		s.opts.Firestore.RemoveTrigger(n.Project, w.Firestore)
	}
	s.opts.Events.Disconnect(context.Background(), w.Wiring)
}

func (s *Service) CreateTrigger(ctx context.Context, r *eventarcpb.CreateTriggerRequest) (*longrunningpb.Operation, error) {
	return s.createTrigger(ctx, r, false)
}

// CreateFunctionTrigger creates an Eventarc trigger owned by Cloud Functions.
func (s *Service) CreateFunctionTrigger(ctx context.Context, r *eventarcpb.CreateTriggerRequest) (*longrunningpb.Operation, error) {
	return s.createTrigger(ctx, r, true)
}

func (s *Service) createTrigger(ctx context.Context, r *eventarcpb.CreateTriggerRequest, managed bool) (*longrunningpb.Operation, error) {
	if _, _, err := parseLocation(r.GetParent()); err != nil {
		return nil, err
	}
	n, err := parseTriggerName(r.GetParent() + "/triggers/" + r.GetTriggerId())
	if err != nil {
		return nil, err
	}
	t := proto.Clone(r.GetTrigger()).(*eventarcpb.Trigger)
	if t == nil {
		t = &eventarcpb.Trigger{}
	}
	t.Name = n.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, existing, _, err := s.triggerLocked(n)
	if existing != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Trigger %s already exists.", n.ID)
	}
	if db == nil {
		return nil, err
	}
	src, err := s.prepareLocked(ctx, n, t, managed)
	if err != nil {
		return nil, err
	}
	if r.GetValidateOnly() {
		md, _ := anypb.New(t)
		return &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/validate", Done: true,
			Result: &longrunningpb.Operation_Response{Response: md}}, nil
	}
	w, err := s.connect(n, t, src)
	if err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	t.Uid, t.CreateTime, t.UpdateTime, t.Etag = randomID(), now, now, randomID()
	if err := saveTrigger(db, t, w); err != nil {
		s.disconnect(n, w)
		return nil, err
	}
	return s.operationLocked(db, n, "create", t)
}

func (s *Service) GetTrigger(_ context.Context, r *eventarcpb.GetTriggerRequest) (*eventarcpb.Trigger, error) {
	n, err := parseTriggerName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, t, _, err := s.triggerLocked(n)
	return t, err
}

func (s *Service) ListTriggers(_ context.Context, r *eventarcpb.ListTriggersRequest) (*eventarcpb.ListTriggersResponse, error) {
	project, _, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	prefix := r.GetParent() + "/triggers/"
	rows, err := db.Query(`SELECT spec FROM eventarc_triggers WHERE name > ? AND name < ? ORDER BY name`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &eventarcpb.ListTriggersResponse{}
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		t := &eventarcpb.Trigger{}
		if err := protojson.Unmarshal([]byte(spec), t); err != nil {
			return nil, err
		}
		out.Triggers = append(out.Triggers, t)
	}
	return out, nil
}

// UpdateTrigger changes a trigger. A change of what it listens to replaces
// its transport; other changes keep it, with the events waiting in it.
func (s *Service) UpdateTrigger(ctx context.Context, r *eventarcpb.UpdateTriggerRequest) (*longrunningpb.Operation, error) {
	in := r.GetTrigger()
	n, err := parseTriggerName(in.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, w, err := s.triggerLocked(n)
	if cur == nil && status.Code(err) == codes.NotFound && r.GetAllowMissing() {
		s.mu.Unlock()
		defer s.mu.Lock()
		return s.CreateTrigger(ctx, &eventarcpb.CreateTriggerRequest{Parent: "projects/" + n.Project + "/locations/" + n.Location, TriggerId: n.ID, Trigger: in, ValidateOnly: r.GetValidateOnly()})
	}
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(cur).(*eventarcpb.Trigger)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"event_filters", "service_account", "destination", "labels", "event_data_content_type", "retry_policy"}
	}
	if err := rest.ApplyMask(upd, in, paths, "name", "uid", "create_time", "transport", "channel"); err != nil {
		return nil, err
	}
	before, _ := sourceOf(cur)
	src, err := s.prepareLocked(ctx, n, upd, false)
	if err != nil {
		return nil, err
	}
	if r.GetValidateOnly() {
		md, _ := anypb.New(upd)
		return &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/validate", Done: true,
			Result: &longrunningpb.Operation_Response{Response: md}}, nil
	}
	if src != before {
		s.disconnect(n, w)
		if w, err = s.connect(n, upd, src); err != nil {
			return nil, err
		}
	}
	upd.UpdateTime, upd.Etag = timestamppb.New(s.opts.Now()), randomID()
	if err := saveTrigger(db, upd, w); err != nil {
		return nil, err
	}
	return s.operationLocked(db, n, "update", upd)
}

func (s *Service) DeleteTrigger(_ context.Context, r *eventarcpb.DeleteTriggerRequest) (*longrunningpb.Operation, error) {
	n, err := parseTriggerName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, t, w, err := s.triggerLocked(n)
	if t == nil && status.Code(err) == codes.NotFound && r.GetAllowMissing() {
		return &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/missing", Done: true,
			Result: &longrunningpb.Operation_Response{Response: mustAny(&emptypb.Empty{})}}, nil
	}
	if err != nil {
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != t.Etag {
		return nil, status.Errorf(codes.Aborted, "Trigger %s has changed since you read it.", n.ID)
	}
	if r.GetValidateOnly() {
		return &longrunningpb.Operation{Name: "projects/" + n.Project + "/locations/" + n.Location + "/operations/validate", Done: true,
			Result: &longrunningpb.Operation_Response{Response: mustAny(t)}}, nil
	}
	s.disconnect(n, w)
	if _, err := db.Exec(`DELETE FROM eventarc_triggers WHERE name = ?`, n.String()); err != nil {
		return nil, err
	}
	return s.operationLocked(db, n, "delete", t)
}

func mustAny(m proto.Message) *anypb.Any {
	a, _ := anypb.New(m)
	return a
}

func (s *Service) GetProvider(_ context.Context, r *eventarcpb.GetProviderRequest) (*eventarcpb.Provider, error) {
	i := strings.LastIndex(r.GetName(), "/providers/")
	if i < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid provider name %q.", r.GetName())
	}
	if _, _, err := parseLocation(r.GetName()[:i]); err != nil {
		return nil, err
	}
	for _, p := range providers {
		if p.Name == r.GetName()[i+len("/providers/"):] {
			out := proto.Clone(p).(*eventarcpb.Provider)
			out.Name = r.GetName()
			return out, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Provider %s was not found.", r.GetName()[i+len("/providers/"):])
}

func (s *Service) ListProviders(_ context.Context, r *eventarcpb.ListProvidersRequest) (*eventarcpb.ListProvidersResponse, error) {
	if _, _, err := parseLocation(r.GetParent()); err != nil {
		return nil, err
	}
	out := &eventarcpb.ListProvidersResponse{}
	for _, p := range providers {
		c := proto.Clone(p).(*eventarcpb.Provider)
		c.Name = r.GetParent() + "/providers/" + p.Name
		out.Providers = append(out.Providers, c)
	}
	sort.Slice(out.Providers, func(i, k int) bool { return out.Providers[i].Name < out.Providers[k].Name })
	return out, nil
}

// ---- Delivery ----

// serveEvent takes a push from a trigger's subscription, turns it into the
// CloudEvent Eventarc sends, and delivers it. A failed delivery goes back to
// Pub/Sub, which redelivers with backoff, unless the trigger's retry policy
// allows one attempt.
func (s *Service) serveEvent(w http.ResponseWriter, r *http.Request, name string) {
	n, err := parseTriggerName(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.mu.Lock()
	_, t, _, err := s.triggerLocked(n)
	s.mu.Unlock()
	if err != nil {
		w.WriteHeader(http.StatusNoContent) // a trigger that's gone: acknowledge
		return
	}
	if t.GetDestination().GetCloudFunction() != "" && s.opts.ManagedIngress != nil && !s.opts.ManagedIngress(r) {
		http.Error(w, "This trigger accepts internal event deliveries.", http.StatusForbidden)
		return
	}
	push, err := io.ReadAll(io.LimitReader(r.Body, maxEvent))
	if err != nil {
		http.Error(w, "Couldn't read the push.", http.StatusBadRequest)
		return
	}
	src, _ := sourceOf(t)
	var headers map[string]string
	var body []byte
	if src.Bucket != "" {
		headers, body, err = events.FromStorageNotification(push)
		if err == nil && (headers["Ce-Type"] != src.EventType || (src.NamePattern != "" && !eventpattern.Match(src.NamePattern, strings.TrimPrefix(headers["Ce-Subject"], "objects/")))) {
			w.WriteHeader(http.StatusNoContent) // not an event this trigger wants
			return
		}
	} else {
		headers, body, err = events.FromPubSubPush(push, t.GetTransport().GetPubsub().GetTopic())
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	code := s.deliver(r.Context(), n, t, headers, body)
	s.recordSent(t.Name, code)
	if (code >= 200 && code < 300) || t.GetRetryPolicy().GetMaxAttempts() == 1 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusBadGateway)
}

// serveFirestoreEvent takes an event Firestore posts for a Firestore trigger
// and delivers it. Firestore retries when this answers an error and the
// trigger's retry policy allows more than one attempt.
func (s *Service) serveFirestoreEvent(w http.ResponseWriter, r *http.Request, name string) {
	n, err := parseTriggerName(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.mu.Lock()
	_, t, _, err := s.triggerLocked(n)
	s.mu.Unlock()
	if err != nil {
		w.WriteHeader(http.StatusNoContent) // a trigger that's gone: acknowledge
		return
	}
	if t.GetDestination().GetCloudFunction() != "" && s.opts.ManagedIngress != nil && !s.opts.ManagedIngress(r) {
		http.Error(w, "This trigger accepts internal event deliveries.", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEvent))
	if err != nil {
		http.Error(w, "Couldn't read the event.", http.StatusBadRequest)
		return
	}
	headers := map[string]string{"Content-Type": "application/protobuf"}
	for k, v := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "ce-") && len(v) > 0 {
			headers[k] = v[0]
		}
	}
	code := s.deliver(r.Context(), n, t, headers, body)
	s.recordSent(t.Name, code)
	if (code >= 200 && code < 300) || t.GetRetryPolicy().GetMaxAttempts() == 1 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusBadGateway)
}

// recordSent notes a delivery for the console.
func (s *Service) recordSent(trigger string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.sent[trigger]
	rec.Count++
	rec.Last, rec.Code = s.opts.Now(), code
	s.sent[trigger] = rec
}

// deliver sends an event to the trigger's destination and returns the
// status it answered, or 0 when it couldn't be reached.
func (s *Service) deliver(ctx context.Context, n triggerName, t *eventarcpb.Trigger, headers map[string]string, body []byte) int {
	if function := t.GetDestination().GetCloudFunction(); function != "" && s.opts.Function != nil {
		h := http.Header{}
		for k, v := range headers {
			h.Set(k, v)
		}
		h.Set("Content-Type", t.EventDataContentType)
		h.Set("Ce-Location", n.Location)
		return s.opts.Function(ctx, function, t.Name, t.ServiceAccount, h, body)
	}
	target, audience := "", ""
	client := s.opts.Client
	switch d := t.GetDestination(); {
	case d.GetCloudRun() != nil:
		cr := d.GetCloudRun()
		if s.opts.Run == nil {
			return 0
		}
		svc, err := s.opts.Run.GetService(ctx, &runpb.GetServiceRequest{Name: "projects/" + n.Project + "/locations/" + cr.Region + "/services/" + cr.Service})
		if err != nil || svc.Uri == "" {
			return 0
		}
		target, audience = strings.TrimSuffix(svc.Uri, "/")+cr.Path, svc.Uri
	case d.GetWorkflow() != "":
		return s.startExecution(ctx, d.GetWorkflow(), headers, body)
	case d.GetCloudFunction() != "":
		if s.opts.Functions == nil {
			return 0
		}
		fn, err := s.opts.Functions.GetFunction(ctx, &functionspb.GetFunctionRequest{Name: d.GetCloudFunction()})
		if err != nil || fn.GetUrl() == "" {
			return 0
		}
		target, audience = fn.GetUrl(), fn.GetUrl()
	case d.GetGke() != nil:
		var err error
		target, client, err = s.kubeTarget(ctx, n.Project, d.GetGke())
		if err != nil {
			return 0
		}
	case d.GetHttpEndpoint() != nil:
		target = d.GetHttpEndpoint().Uri
	default:
		return 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if t.EventDataContentType != "" && (t.Channel == "" || req.Header.Get("Content-Type") == "") {
		req.Header.Set("Content-Type", t.EventDataContentType)
	}
	req.Header.Set("Ce-Location", n.Location)
	if audience != "" {
		req.Header.Set("Authorization", "Bearer "+delivery.IDToken(t.ServiceAccount, audience, s.opts.Now()))
	}
	res, err := client.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	return res.StatusCode
}

// TriggerSummary describes a trigger for the console.
type TriggerSummary struct {
	ID, Location, Event, Source, Destination string
	// LastEvent describes the last delivery since gcp-local started, ""
	// when there's been none.
	LastEvent string
}

// lastEvent describes a trigger's deliveries for the console.
func lastEvent(r sentRecord) string {
	if r.Count == 0 {
		return ""
	}
	answer := "couldn't reach it"
	if r.Code != 0 {
		answer = "answered " + strconv.Itoa(r.Code)
	}
	events := "1 event"
	if r.Count != 1 {
		events = strconv.Itoa(r.Count) + " events"
	}
	return events + "; last at " + r.Last.Format("15:04:05") + ", " + answer
}

// Summaries lists a project's triggers.
func (s *Service) Summaries(project string) []TriggerSummary {
	triggers, _ := s.projectTriggers(project)
	s.mu.Lock()
	sent := map[string]sentRecord{}
	for k, v := range s.sent {
		sent[k] = v
	}
	s.mu.Unlock()
	var out []TriggerSummary
	for _, t := range triggers {
		n, _ := parseTriggerName(t.Name)
		src, _ := sourceOf(t)
		sum := TriggerSummary{ID: n.ID, Location: n.Location, Event: src.EventType, LastEvent: lastEvent(sent[t.Name])}
		switch {
		case src.Channel != "":
			sum.Source = src.Channel
		case src.EventType == auditWritten:
			sum.Source = "Cloud Audit Logs"
		case src.Bucket != "":
			sum.Source = "bucket " + src.Bucket
		case firestore.EntityEventType(src.EventType):
			sum.Source = "entities " + src.Firestore.Document
		case firestore.EventType(src.EventType):
			sum.Source = "documents " + src.Firestore.Document
		default:
			topic := t.GetTransport().GetPubsub().GetTopic()
			sum.Source = "topic " + topic[strings.LastIndex(topic, "/")+1:]
		}
		switch d := t.GetDestination(); {
		case d.GetCloudRun() != nil:
			sum.Destination = "Cloud Run: " + d.GetCloudRun().Service + d.GetCloudRun().Path
		case d.GetCloudFunction() != "":
			sum.Destination = "Cloud Functions: " + d.GetCloudFunction()
		case d.GetHttpEndpoint() != nil:
			sum.Destination = d.GetHttpEndpoint().Uri
		case d.GetWorkflow() != "":
			sum.Destination = d.GetWorkflow()
		case d.GetCloudFunction() != "":
			sum.Destination = d.GetCloudFunction()
		case d.GetGke() != nil:
			g := d.GetGke()
			sum.Destination = "GKE: " + g.Cluster + "/" + g.Namespace + "/" + g.Service
		}
		out = append(out, sum)
	}
	return out
}

func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// messageOf is an error's message without a gRPC status prefix.
func messageOf(err error) string {
	if st, ok := status.FromError(err); ok {
		return st.Message()
	}
	return err.Error()
}

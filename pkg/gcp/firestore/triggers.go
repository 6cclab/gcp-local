package firestore

import (
	"encoding/json"
	"log"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// Trigger is an Eventarc trigger on Firestore documents, as a Cloud Run
// function or an Eventarc trigger declares it. The emulator posts each
// matching change, as a CloudEvent, to the Firestore port at
// /functions/projects/{project}/triggers/{id}, and gcp-local passes it to
// Target.
type Trigger struct {
	EventType string `json:"eventType"` // google.cloud.firestore.document.v1.written, …
	Database  string `json:"database"`  // a database ID, such as (default)
	Namespace string `json:"namespace"`
	Document  string `json:"document"` // a document path, or a pattern: users/{userId}
	Pattern   bool   `json:"pattern"`  // Document is a path pattern
	Target    string `json:"target"`   // the URL events are posted to
	Retry     bool   `json:"retry"`    // a failed delivery is tried again
}

// Filter is an event filter, as Eventarc and functions name them.
type Filter struct{ Attribute, Value, Operator string }

// EventType reports whether t is an event type routed by Firestore.
func EventType(t string) bool {
	rest, native := strings.CutPrefix(t, "google.cloud.firestore.document.v1.")
	return native && isChangeType(rest) || EntityEventType(t)
}

// NewTrigger reads a Firestore trigger's filters: database and document
// (exact, or a pattern with the match-path-pattern operator), and optionally
// namespace. The emulator does the matching.
func NewTrigger(eventType string, filters []Filter) (Trigger, error) {
	t := Trigger{EventType: eventType}
	entity := EntityEventType(eventType)
	pathAttribute := "document"
	if entity {
		pathAttribute = "entity"
	}
	for _, f := range filters {
		switch {
		case f.Attribute == "database" && f.Operator == "":
			t.Database = f.Value
		case f.Attribute == "namespace" && f.Operator == "":
			t.Namespace = f.Value
		case f.Attribute == pathAttribute && (f.Operator == "" || f.Operator == "match-path-pattern"):
			t.Document, t.Pattern = f.Value, f.Operator != ""
		default:
			return t, status.Errorf(codes.InvalidArgument, "A Firestore trigger takes the event filters database, %s (exact, or with the match-path-pattern operator) and namespace, not %s.", pathAttribute, f.Attribute)
		}
	}
	if t.Database == "" || !entity && t.Document == "" {
		return t, status.Errorf(codes.InvalidArgument, "A Firestore trigger needs the event filters database and %s.", pathAttribute)
	}
	if t.Document != "" {
		if err := checkDocumentPath(t.Document, t.Pattern); err != nil {
			return t, err
		}
	}
	return t, nil
}

// checkDocumentPath checks a document filter: segments between slashes,
// where a pattern's segment may also be *, ** or a {name}, {name=*} or
// {name=**} wildcard.
func checkDocumentPath(path string, pattern bool) error {
	bad := func(why string) error {
		return status.Errorf(codes.InvalidArgument, "Invalid document filter %q: %s.", path, why)
	}
	for _, seg := range strings.Split(path, "/") {
		switch {
		case seg == "":
			return bad("use a path like users/{userId}, without a leading, trailing or doubled slash")
		case !pattern && strings.ContainsAny(seg, "{}*"):
			return bad("wildcards need the match-path-pattern operator")
		case strings.ContainsAny(seg, "{}") && !wildcard.MatchString(seg):
			return bad("write a wildcard as {name}, {name=*} or {name=**}")
		}
	}
	return nil
}

var wildcard = regexp.MustCompile(`^\{[A-Za-z_][A-Za-z0-9_]*(=\*\*?)?\}$`)

// EventPathPrefix starts the paths the emulator posts trigger events to.
const EventPathPrefix = "/functions/projects/"

// SetTrigger adds or replaces a trigger. It's kept, and registered with the
// emulator each time it starts.
func (s *Service) SetTrigger(project, id string, t Trigger) error {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return err
	}
	if t.Namespace == "" && !EntityEventType(t.EventType) {
		t.Namespace = "(default)"
	}
	if s.opts.EventsHost == "" && !EntityEventType(t.EventType) {
		return status.Error(codes.Unavailable, "Firestore isn't set up to take trigger events.")
	}
	spec, _ := json.Marshal(t)
	s.mu.Lock()
	db, err := s.db(project)
	if err == nil {
		_, err = db.Exec(`INSERT INTO fs_triggers (id, spec) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET spec = excluded.spec`, id, string(spec))
	}
	addr := s.triggerAddr
	s.mu.Unlock()
	if err != nil || addr == "" {
		return err // otherwise registered when the emulator starts
	}
	return s.register(addr, project, id, t)
}

// RemoveTrigger forgets a trigger. The emulator has no way to drop one, so
// it keeps posting until it restarts; the functions port ignores events for
// triggers no function has.
func (s *Service) RemoveTrigger(project, id string) error {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM fs_triggers WHERE id = ?`, id)
	return err
}

func (s *Service) register(addr, project, id string, t Trigger) error {
	if EntityEventType(t.EventType) {
		return nil
	}
	match := "EXACT"
	if t.Pattern {
		match = "PATH_PATTERN"
	}
	err := s.emulatorCall(addr, "projects/"+project+"/eventarcTrigger?eventarcTriggerId="+id, map[string]any{
		"eventType": t.EventType, "database": t.Database, "namespace": t.Namespace,
		"document": map[string]string{"value": t.Document, "matchType": match},
	})
	if err != nil {
		return status.Errorf(codes.Internal, "The Firestore emulator didn't take trigger %s: %v", id, err)
	}
	return nil
}

// registerAll registers every kept trigger with a just-started emulator.
func (s *Service) registerAll(addr string) {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return
	}
	type entry struct {
		project, id string
		t           Trigger
	}
	var all []entry
	s.mu.Lock()
	s.triggerAddr = addr
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			continue
		}
		rows, err := db.Query(`SELECT id, spec FROM fs_triggers`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var e entry
			var spec string
			if rows.Scan(&e.id, &spec) == nil && json.Unmarshal([]byte(spec), &e.t) == nil {
				e.project = p
				all = append(all, e)
			}
		}
		rows.Close()
	}
	s.mu.Unlock()
	for _, e := range all {
		if err := s.register(addr, e.project, e.id, e.t); err != nil {
			log.Printf("firestore: %v", err)
		}
	}
}

// ParseEventPath reads the project and trigger ID from an event's path.
func ParseEventPath(path string) (project, id string, ok bool) {
	rest, ok := strings.CutPrefix(path, EventPathPrefix)
	if !ok {
		return "", "", false
	}
	project, id, ok = strings.Cut(rest, "/triggers/")
	return project, id, ok && project != "" && id != "" && !strings.Contains(id, "/")
}

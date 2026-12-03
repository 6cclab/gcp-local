package firestore

import (
	"encoding/json"
	"log"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"local-stack/pkg/localstack"
)

// Trigger is an Eventarc trigger on Firestore documents, as a Cloud Run
// function declares it. The emulator posts each matching change, as a
// CloudEvent, to FunctionsHost at /functions/projects/{project}/triggers/{id}.
type Trigger struct {
	EventType string `json:"eventType"` // google.cloud.firestore.document.v1.written, …
	Database  string `json:"database"`  // a database ID, such as (default)
	Namespace string `json:"namespace"`
	Document  string `json:"document"` // a document path, or a pattern: users/{userId}
	Pattern   bool   `json:"pattern"`  // Document is a path pattern
}

// EventPathPrefix starts the paths the emulator posts trigger events to.
const EventPathPrefix = "/functions/projects/"

// SetTrigger adds or replaces a trigger. It's kept, and registered with the
// emulator each time it starts.
func (s *Service) SetTrigger(project, id string, t Trigger) error {
	if err := localstack.ValidateProjectID(project); err != nil {
		return err
	}
	if t.Namespace == "" {
		t.Namespace = "(default)"
	}
	if s.opts.FunctionsHost == "" {
		return status.Error(codes.Unavailable, "Cloud Run functions isn't running, so Firestore can't deliver events.")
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
	if err := localstack.ValidateProjectID(project); err != nil {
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
	projects, err := localstack.ListProjects(s.stateDir)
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

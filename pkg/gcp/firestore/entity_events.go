package firestore

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/eventpattern"
)

const entityEventPrefix = "google.cloud.datastore.entity.v1."

// EntityEventType reports whether t is a Datastore entity event type.
func EntityEventType(t string) bool {
	t, ok := strings.CutPrefix(t, entityEventPrefix)
	return ok && isChangeType(t)
}

func isChangeType(t string) bool {
	switch strings.TrimSuffix(t, ".withAuthContext") {
	case "created", "updated", "deleted", "written":
		return true
	default:
		return false
	}
}

// EntityEventsEnabled lets Datastore bypass the extra lookups when no entity
// triggers are registered for the database.
func (s *Service) EntityEventsEnabled(project, database string) bool {
	return len(s.entityTriggers(project, database)) != 0
}

type entityTrigger struct {
	id   string
	spec Trigger
}

func (s *Service) entityTriggers(project, database string) []entityTrigger {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	db, err := s.db(project)
	if err != nil {
		return nil
	}
	rows, err := db.Query(`SELECT id, spec FROM fs_triggers`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var matches []entityTrigger
	for rows.Next() {
		var id string
		var raw []byte
		var t Trigger
		if rows.Scan(&id, &raw) == nil && json.Unmarshal(raw, &t) == nil && EntityEventType(t.EventType) && t.Database == database {
			matches = append(matches, entityTrigger{id, t})
		}
	}
	return matches
}

// PublishEntity sends a committed Datastore change through the same target
// delivery and retry path as Firestore events.
func (s *Service) PublishEntity(project, database, namespace, entity, change string, headers http.Header, body []byte) {
	for _, trigger := range s.entityTriggers(project, database) {
		t := trigger.spec
		if t.Target == "" || t.Namespace != "" && t.Namespace != "*" && t.Namespace != namespace ||
			t.Document != "" && !triggerPathMatches(t, entity) {
			continue
		}
		kind := strings.TrimSuffix(strings.TrimPrefix(t.EventType, entityEventPrefix), ".withAuthContext")
		if kind != "written" && kind != change {
			continue
		}
		h := headers.Clone()
		h.Set("Ce-Type", t.EventType)
		if !strings.HasSuffix(t.EventType, ".withAuthContext") {
			h.Del("Ce-Authtype")
			h.Del("Ce-Authid")
		}
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		s.deliveries.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.deliveries.Done()
			s.deliver(trigger.id, t, h, body)
		}()
	}
}

func triggerPathMatches(t Trigger, value string) bool {
	if !t.Pattern {
		return t.Document == value
	}
	return eventpattern.Match(t.Document, value)
}

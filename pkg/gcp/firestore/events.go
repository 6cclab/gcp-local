package firestore

// Trigger events: the emulator posts each document change, as a CloudEvent,
// to the Firestore port (its --functions_emulator setting). gcp-local
// fixes what differs from Eventarc's events and passes each one to the URL
// its trigger names, retrying when the trigger asks for it.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/googleapis/google-cloudevents-go/cloud/firestoredata"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
)

// maxEvent caps an event's body.
const maxEvent = 10 << 20

// Retries follow Eventarc's: exponential backoff from 10 seconds to 10
// minutes, for up to 24 hours.
const (
	retryMin = 10 * time.Second
	retryMax = 10 * time.Minute
	retryAge = 24 * time.Hour
)

// EventHeaders returns the CloudEvent headers of an emulator event as
// Eventarc sends them: the emulator doubles "projects/" in ce-source, and
// sends ce-datacontenttype next to content-type, which a CloudEvents receiver
// (the Cloud Run hello image, for one) refuses as a conflict.
func EventHeaders(in http.Header) http.Header {
	h := http.Header{}
	for k, v := range in {
		if strings.HasPrefix(strings.ToLower(k), "ce-") {
			h[k] = v
		}
	}
	h.Set("Ce-Source", strings.Replace(h.Get("Ce-Source"), "/projects/projects/", "/projects/", 1))
	h.Del("Ce-Datacontenttype")
	h.Set("Content-Type", "application/protobuf")
	return h
}

// EventBody returns the protobuf DocumentEventData of an emulator event: the
// emulator sends it base64-encoded, and leaves the update mask of an update
// empty, where Firestore lists the fields that changed.
func EventBody(raw []byte) []byte {
	body := raw // already protobuf, unless it's base64
	if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw))); err == nil {
		body = b
	}
	var data firestoredata.DocumentEventData
	if err := proto.Unmarshal(body, &data); err != nil || data.Value == nil || data.OldValue == nil || len(data.UpdateMask.GetFieldPaths()) > 0 {
		return body
	}
	data.UpdateMask = &firestoredata.DocumentMask{FieldPaths: ChangedFields(data.OldValue, data.Value)}
	out, err := proto.Marshal(&data)
	if err != nil {
		return body
	}
	return out
}

// ChangedFields lists the field paths whose values differ between two
// versions of a document, sorted: a field added, removed or changed, and
// inside a map that's in both, the fields that changed.
func ChangedFields(old, now *firestoredata.Document) []string {
	var paths []string
	diffFields("", old.GetFields(), now.GetFields(), &paths)
	sort.Strings(paths)
	return paths
}

func diffFields(prefix string, old, now map[string]*firestoredata.Value, paths *[]string) {
	for k := range old {
		if _, ok := now[k]; !ok {
			*paths = append(*paths, prefix+fieldPathSegment(k))
		}
	}
	for k, v := range now {
		o, ok := old[k]
		switch {
		case !ok:
			*paths = append(*paths, prefix+fieldPathSegment(k))
		case o.GetMapValue() != nil && v.GetMapValue() != nil:
			diffFields(prefix+fieldPathSegment(k)+".", o.GetMapValue().GetFields(), v.GetMapValue().GetFields(), paths)
		case !proto.Equal(o, v):
			*paths = append(*paths, prefix+fieldPathSegment(k))
		}
	}
}

var simpleField = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// fieldPathSegment is a field name as it appears in a field path: names that
// aren't simple identifiers are quoted with backticks.
func fieldPathSegment(name string) string {
	if simpleField.MatchString(name) {
		return name
	}
	return "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(name) + "`"
}

func (s *Service) trigger(project, id string) (Trigger, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return Trigger{}, false
	}
	var spec string
	var t Trigger
	err = db.QueryRow(`SELECT spec FROM fs_triggers WHERE id = ?`, id).Scan(&spec)
	if err != nil || json.Unmarshal([]byte(spec), &t) != nil {
		return Trigger{}, false
	}
	return t, true
}

// serveEvent takes an event from the emulator and delivers it in the
// background, so a slow or failing function never holds up the emulator.
// An event for a trigger that's gone (the emulator can't drop one) is
// acknowledged and dropped.
func (s *Service) serveEvent(w http.ResponseWriter, r *http.Request, project, id string) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxEvent))
	if err != nil {
		http.Error(w, "Couldn't read the event.", http.StatusBadRequest)
		return
	}
	t, ok := s.trigger(project, id)
	// Close cancels the context under the lock, so a delivery added here is
	// one Close waits for.
	s.mu.Lock()
	live := ok && t.Target != "" && s.ctx.Err() == nil
	if live {
		s.deliveries.Add(1)
	}
	s.mu.Unlock()
	if live {
		h, body := EventHeaders(r.Header), EventBody(raw)
		go func() {
			defer s.deliveries.Done()
			if strings.HasSuffix(t.EventType, ".withAuthContext") {
				identity := s.eventIdentity(h, body)
				h.Set("Ce-Authtype", identity.typ)
				h.Del("Ce-Authid")
				if identity.id != "" {
					h.Set("Ce-Authid", identity.id)
				}
			}
			s.deliver(id, t, h, body)
		}()
	}
	w.WriteHeader(http.StatusNoContent)
}

// deliver posts an event to its trigger's target until it answers 2xx. A
// trigger that doesn't retry gets one attempt.
func (s *Service) deliver(id string, t Trigger, h http.Header, body []byte) {
	start := s.opts.Now()
	for attempt := 1; ; attempt++ {
		code := s.post(t.Target, h, body)
		if code >= 200 && code < 300 {
			return
		}
		if !t.Retry || s.opts.Now().Sub(start) >= retryAge {
			log.Printf("firestore: trigger %s: %s answered %d; the event is dropped", id, t.Target, code)
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.opts.Wait(delivery.Backoff(attempt, retryMin, retryMax, 6)):
		}
	}
}

// post sends one attempt and returns the status it got, or 0.
func (s *Service) post(target string, h http.Header, body []byte) int {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header = h.Clone()
	client := s.opts.EventClient
	if client == nil {
		client = s.client
	}
	res, err := client.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	return res.StatusCode
}

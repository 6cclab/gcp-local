package firestore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/googleapis/google-cloudevents-go/cloud/firestoredata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

type eventIdentity struct{ typ, id string }

type writeIdentity struct {
	eventIdentity
	done       chan struct{}
	document   string
	version    time.Time
	oldVersion time.Time
	finished   time.Time
	deleted    bool
	success    bool
}

type writeContextKey struct{}

type documentWrite struct {
	name    string
	deleted bool
}

func credentials(r *http.Request, tokens *iamcheck.Tokens, db string, now time.Time) eventIdentity {
	token := iamcheck.BearerToken(r)
	if email := serviceAccountEmail(tokens, token); email != "" {
		return eventIdentity{"service_account", email}
	}
	// Firebase's emulator issues unsigned ID tokens. Only accept that token
	// format here, and require issuer and audience to identify this project.
	parts := strings.Split(token, ".")
	project, err := parseDatabase(db)
	if err == nil && len(parts) == 3 && parts[2] == "" {
		head, hErr := base64.RawURLEncoding.DecodeString(parts[0])
		body, bErr := base64.RawURLEncoding.DecodeString(parts[1])
		var h struct{ Alg string }
		var c struct {
			Iss, Aud, Sub string
			Exp           int64
		}
		if hErr == nil && bErr == nil && json.Unmarshal(head, &h) == nil && json.Unmarshal(body, &c) == nil &&
			h.Alg == "none" && c.Iss == "https://securetoken.google.com/"+project && c.Aud == project && c.Sub != "" && c.Exp > now.Unix() {
			return eventIdentity{"user", c.Sub}
		}
	}
	return eventIdentity{"unknown", ""}
}

func serviceAccountEmail(tokens *iamcheck.Tokens, token string) string {
	if tokens != nil {
		if p, err := tokens.Resolve(token); err == nil {
			if email, ok := strings.CutPrefix(p.Member, "serviceAccount:"); ok {
				return email
			}
		}
	}
	return ""
}

// RequestAuthContext returns the CloudEvent auth extensions for a Datastore write.
func (s *Service) RequestAuthContext(r *http.Request, database string) (string, string) {
	identity := credentials(r, s.opts.Tokens, database, s.opts.Now())
	return identity.typ, identity.id
}

func requestWrites(req *http.Request, database string) (string, []documentWrite) {
	grpc := isGRPC(req)
	var writes []*pb.Write
	var single []documentWrite
	method := req.URL.Path[strings.LastIndexAny(req.URL.Path, "/:")+1:]
	switch {
	case method == "Commit" || method == "commit":
		r := &pb.CommitRequest{}
		if gcplocal.ReadUnary(req, grpc, r) == nil {
			writes = r.GetWrites()
			if grpc {
				database = r.GetDatabase()
			}
		}
	case method == "BatchWrite" || method == "batchWrite":
		r := &pb.BatchWriteRequest{}
		if gcplocal.ReadUnary(req, grpc, r) == nil {
			writes = r.GetWrites()
			if grpc {
				database = r.GetDatabase()
			}
		}
	case grpc && method == "CreateDocument":
		r := &pb.CreateDocumentRequest{}
		if gcplocal.ReadUnary(req, grpc, r) == nil {
			single = append(single, documentWrite{r.GetParent() + "/" + r.GetCollectionId() + "/" + r.GetDocumentId(), false})
		}
	case grpc && method == "UpdateDocument":
		r := &pb.UpdateDocumentRequest{}
		if gcplocal.ReadUnary(req, grpc, r) == nil {
			single = append(single, documentWrite{r.GetDocument().GetName(), false})
		}
	case grpc && method == "DeleteDocument":
		r := &pb.DeleteDocumentRequest{}
		if gcplocal.ReadUnary(req, grpc, r) == nil {
			single = append(single, documentWrite{r.GetName(), true})
		}
	case !grpc && (req.Method == http.MethodPatch || req.Method == http.MethodDelete):
		if name := strings.TrimPrefix(req.URL.Path, "/v1/"); strings.HasPrefix(name, database+"/documents/") {
			single = append(single, documentWrite{name, req.Method == http.MethodDelete})
		}
	case !grpc && req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/v1/"+database+"/documents/"):
		single = append(single, documentWrite{strings.TrimPrefix(req.URL.Path, "/v1/") + "/" + req.URL.Query().Get("documentId"), false})
	}
	for _, w := range writes {
		name := w.GetUpdate().GetName()
		if name == "" {
			name = w.GetTransform().GetDocument()
		}
		if name == "" {
			name = w.GetDelete()
		}
		single = append(single, documentWrite{name, w.GetDelete() != ""})
	}
	if database == "" && len(single) > 0 {
		database = databaseOf(single[0].name)
	}
	return database, single
}

func (s *Service) recordWriteIdentity(req *http.Request, addr, db string, writes []documentWrite) func() {
	identity := credentials(req, s.opts.Tokens, db, s.opts.Now())
	if identity.typ == "unknown" || len(writes) == 0 {
		return func() {}
	}
	records := make([]*writeIdentity, len(writes))
	for i, w := range writes {
		if w.name == "" {
			continue
		}
		record := &writeIdentity{eventIdentity: identity, done: make(chan struct{}), deleted: w.deleted, document: w.name}
		if w.deleted {
			var old struct{ UpdateTime *time.Time }
			if err := s.emulatorDo(req.Context(), http.MethodGet, addr, "/v1/"+w.name, nil, &old); err == nil && old.UpdateTime != nil {
				record.oldVersion = *old.UpdateTime
			}
		}
		records[i] = record
		s.authMu.Lock()
		s.writeIdentities[w.name] = append(s.writeIdentities[w.name], record)
		s.authMu.Unlock()
	}
	*req = *req.WithContext(context.WithValue(req.Context(), writeContextKey{}, records))
	return func() {
		s.authMu.Lock()
		defer s.authMu.Unlock()
		now := s.opts.Now()
		for _, record := range records {
			if record != nil {
				record.finished = now
				close(record.done)
			}
		}
	}
}

func (s *Service) pruneWriteIdentities(now time.Time) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	for name, entries := range s.writeIdentities {
		keep := entries[:0]
		for _, entry := range entries {
			if entry.finished.IsZero() || now.Sub(entry.finished) < time.Minute {
				keep = append(keep, entry)
			}
		}
		clear(entries[len(keep):])
		if len(keep) == 0 {
			delete(s.writeIdentities, name)
		} else {
			s.writeIdentities[name] = keep
		}
	}
}

func (s *Service) recordWriteResult(res *http.Response) {
	records, ok := res.Request.Context().Value(writeContextKey{}).([]*writeIdentity)
	if !ok || len(records) == 0 || res.StatusCode/100 != 2 {
		return
	}
	fake := res.Request.Clone(res.Request.Context())
	fake.Header = res.Header
	fake.Body = res.Body
	// These write RPCs have one response message. Restore it to the proxy
	// before forwarding, including when the upstream returned an error.
	var versions []*timestamppb.Timestamp
	var successes []bool
	var document string
	path := res.Request.URL.Path
	switch {
	case strings.HasSuffix(path, "Commit") || strings.HasSuffix(path, ":commit"):
		out := &pb.CommitResponse{}
		if gcplocal.ReadUnary(fake, isGRPC(res.Request), out) == nil {
			for i, result := range out.GetWriteResults() {
				version := result.GetUpdateTime()
				if i < len(records) && records[i] != nil && records[i].deleted {
					version = out.GetCommitTime()
				}
				versions = append(versions, version)
				successes = append(successes, true)
			}
		}
	case strings.HasSuffix(path, "BatchWrite") || strings.HasSuffix(path, ":batchWrite"):
		out := &pb.BatchWriteResponse{}
		if gcplocal.ReadUnary(fake, isGRPC(res.Request), out) == nil {
			for i, result := range out.GetWriteResults() {
				versions = append(versions, result.GetUpdateTime())
				successes = append(successes, i < len(out.GetStatus()) && out.GetStatus()[i].GetCode() == 0)
			}
		}
	case strings.HasSuffix(path, "CreateDocument") || strings.HasSuffix(path, "UpdateDocument") || res.Request.Method == http.MethodPatch || !isGRPC(res.Request) && res.Request.Method == http.MethodPost:
		out := &pb.Document{}
		if gcplocal.ReadUnary(fake, isGRPC(res.Request), out) == nil {
			versions = append(versions, out.GetUpdateTime())
			successes = append(successes, true)
			document = out.GetName()
		}
	case res.Request.Method == http.MethodDelete:
		successes = append(successes, true)
	case strings.HasSuffix(path, "DeleteDocument"):
		if gcplocal.ReadUnary(fake, true, &emptypb.Empty{}) == nil && res.Trailer.Get("Grpc-Status") == "0" {
			successes = append(successes, true)
		}
	}
	res.Body = fake.Body
	s.authMu.Lock()
	defer s.authMu.Unlock()
	for i, success := range successes {
		if i < len(records) && records[i] != nil && success {
			records[i].success = true
			if document != "" {
				records[i].document = document
			}
			if i < len(versions) && versions[i] != nil {
				records[i].version = versions[i].AsTime()
			}
		}
	}
}

func (s *Service) eventIdentity(headers http.Header, body []byte) eventIdentity {
	unknown := eventIdentity{"unknown", ""}
	var data firestoredata.DocumentEventData
	if proto.Unmarshal(body, &data) != nil {
		return unknown
	}
	doc, deleted := data.GetValue(), data.GetValue() == nil
	version := doc.GetUpdateTime().AsTime()
	if deleted {
		doc = data.GetOldValue()
		version, _ = time.Parse(time.RFC3339Nano, headers.Get("Ce-Time"))
	}
	s.authMu.Lock()
	name := doc.GetName()
	records := append([]*writeIdentity(nil), s.writeIdentities[name]...)
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		records = append(records, s.writeIdentities[name[:i+1]]...)
	}
	s.authMu.Unlock()
	var matched *writeIdentity
	for _, record := range records {
		select {
		case <-record.done:
		case <-s.ctx.Done():
			return unknown
		}
		s.authMu.Lock()
		match := record.success && record.deleted == deleted &&
			!version.IsZero() && record.version.Equal(version)
		if deleted && record.success && record.deleted {
			// The emulator rounds ce-time to seconds. Compare the old
			// document version to separate deletes within that second.
			match = !record.oldVersion.IsZero() && record.oldVersion.Equal(doc.GetUpdateTime().AsTime()) &&
				(record.version.IsZero() || record.version.Truncate(time.Second).Equal(version))
		}
		match = match && record.document == name
		s.authMu.Unlock()
		if match {
			if matched != nil && matched.eventIdentity != record.eventIdentity {
				return unknown
			}
			matched = record
		}
	}
	if matched != nil {
		return matched.eventIdentity
	}
	return unknown
}

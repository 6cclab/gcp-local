package datastore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/datastore/apiv1/datastorepb"
	"github.com/googleapis/google-cloudevents-go/cloud/datastoredata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type commitContextKey struct{}

type entityCommit struct {
	request          *pb.CommitRequest
	before           map[string]*pb.EntityResult
	authType, authID string
}

func (s *Service) beforeCommit(ctx context.Context, addr string, req *pb.CommitRequest, request *http.Request) (*entityCommit, error) {
	if s.opts.Events == nil || !s.opts.Events.EntityEventsEnabled(req.GetProjectId(), eventDatabase(req.GetDatabaseId())) {
		return nil, nil
	}
	var keys []*pb.Key
	for _, m := range req.GetMutations() {
		k := mutationKey(m)
		if k != nil && !incomplete(k) {
			keys = append(keys, k)
		}
	}
	found, err := s.lookup(ctx, addr, req, keys)
	typ, id := s.opts.Events.RequestAuthContext(request, "projects/"+req.GetProjectId()+"/databases/"+eventDatabase(req.GetDatabaseId()))
	return &entityCommit{request: req, before: found, authType: typ, authID: id}, err
}

func (s *Service) afterCommit(ctx context.Context, addr string, req *entityCommit, res *pb.CommitResponse) error {
	if len(req.request.GetMutations()) != len(res.GetMutationResults()) {
		return nil
	}
	var keys []*pb.Key
	for i, m := range req.request.GetMutations() {
		result := res.GetMutationResults()[i]
		if result.GetConflictDetected() {
			continue
		}
		key := result.GetKey()
		if key == nil {
			key = mutationKey(m)
		}
		if key != nil && !incomplete(key) {
			keys = append(keys, key)
		}
	}
	after, err := s.lookup(ctx, addr, req.request, keys)
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, key := range keys {
		id := canonicalKey(key)
		if !seen[id] {
			seen[id] = true
			s.publishEntity(req, key, req.before[id], after[id])
		}
	}
	return nil
}

func (s *Service) lookup(ctx context.Context, addr string, commit *pb.CommitRequest, keys []*pb.Key) (map[string]*pb.EntityResult, error) {
	found := make(map[string]*pb.EntityResult)
	for len(keys) != 0 {
		size := min(1000, len(keys))
		req := &pb.LookupRequest{ProjectId: commit.GetProjectId(), DatabaseId: commit.GetDatabaseId(), Keys: keys[:size]}
		res := &pb.LookupResponse{}
		if err := s.datastoreCall(ctx, addr, commit.GetProjectId(), "lookup", req, res); err != nil {
			return nil, err
		}
		for _, result := range res.GetFound() {
			found[canonicalKey(result.GetEntity().GetKey())] = result
		}
		if len(res.GetDeferred()) != 0 {
			return nil, fmt.Errorf("entity lookup was deferred")
		}
		keys = keys[size:]
	}
	return found, nil
}

func (s *Service) datastoreCall(ctx context.Context, addr, project, method string, in, out proto.Message) error {
	data, err := protojson.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/projects/"+project+":"+method, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Datastore %s returned %d: %s", method, res.StatusCode, body)
	}
	return protojson.Unmarshal(body, out)
}

func mutationKey(m *pb.Mutation) *pb.Key {
	switch {
	case m.GetInsert() != nil:
		return m.GetInsert().GetKey()
	case m.GetUpdate() != nil:
		return m.GetUpdate().GetKey()
	case m.GetUpsert() != nil:
		return m.GetUpsert().GetKey()
	default:
		return m.GetDelete()
	}
}

func incomplete(key *pb.Key) bool {
	path := key.GetPath()
	return len(path) == 0 || path[len(path)-1].GetIdType() == nil
}

func canonicalKey(key *pb.Key) string {
	// The request may omit project or database in the key. The enclosing
	// Commit request fixes both, so compare just namespace and path.
	return key.GetPartitionId().GetNamespaceId() + "\x00" + entityPath(key)
}

func eventDatabase(id string) string {
	if id == "" {
		return "(default)"
	}
	return id
}

func entityPath(key *pb.Key) string {
	segments := make([]string, 0, 2*len(key.GetPath()))
	for _, p := range key.GetPath() {
		name := escapeEntitySegment(p.GetName())
		if id := p.GetId(); id != 0 {
			name = "__id" + strconv.FormatInt(id, 10) + "__"
		}
		segments = append(segments, escapeEntitySegment(p.GetKind()), name)
	}
	return strings.Join(segments, "/")
}

func escapeEntitySegment(s string) string {
	switch s {
	case ".":
		return "__esc~2__"
	case "..":
		return "__esc~2~2__"
	default:
		if strings.ContainsAny(s, "~/") {
			return "__esc" + strings.NewReplacer("~", "~0", "/", "~1").Replace(s) + "__"
		}
		return s
	}
}

func eventEntity(in *pb.EntityResult) *datastoredata.EntityResult {
	if in == nil {
		return nil
	}
	out := &datastoredata.EntityResult{}
	// The event API uses the Datastore wire schema for entity snapshots.
	b, _ := proto.Marshal(in)
	_ = proto.Unmarshal(b, out)
	return out
}

func (s *Service) publishEntity(commit *entityCommit, key *pb.Key, old, now *pb.EntityResult) {
	req := commit.request
	event := &datastoredata.EntityEventData{OldValue: eventEntity(old), Value: eventEntity(now)}
	var change string
	switch {
	case old == nil && now != nil:
		change = "created"
	case old != nil && now == nil:
		change = "deleted"
	case old != nil && !proto.Equal(old.GetEntity(), now.GetEntity()):
		change = "updated"
		event.UpdateMask = &datastoredata.PropertyMask{}
		for name, value := range old.GetEntity().GetProperties() {
			if !proto.Equal(value, now.GetEntity().GetProperties()[name]) {
				event.UpdateMask.PropertyPaths = append(event.UpdateMask.PropertyPaths, name)
			}
		}
		for name := range now.GetEntity().GetProperties() {
			if _, ok := old.GetEntity().GetProperties()[name]; !ok {
				event.UpdateMask.PropertyPaths = append(event.UpdateMask.PropertyPaths, name)
			}
		}
		sort.Strings(event.UpdateMask.PropertyPaths)
	default:
		return
	}
	body, err := proto.Marshal(event)
	if err != nil {
		return
	}
	db, namespace := eventDatabase(req.GetDatabaseId()), eventDatabase(key.GetPartitionId().GetNamespaceId())
	entity := entityPath(key)
	h := make(http.Header)
	h.Set("Content-Type", "application/protobuf")
	h.Set("Ce-Specversion", "1.0")
	h.Set("Ce-Id", newID())
	h.Set("Ce-Time", s.opts.Now().UTC().Format(time.RFC3339Nano))
	h.Set("Ce-Source", "//firestore.googleapis.com/projects/"+req.GetProjectId()+"/databases/"+db)
	h.Set("Ce-Subject", "entities/"+entity)
	h.Set("Ce-Project", req.GetProjectId())
	h.Set("Ce-Database", db)
	h.Set("Ce-Namespace", namespace)
	h.Set("Ce-Entity", entity)
	h.Set("Ce-Authtype", commit.authType)
	if commit.authID != "" {
		h.Set("Ce-Authid", commit.authID)
	}
	s.opts.Events.PublishEntity(req.GetProjectId(), db, namespace, entity, change, h, body)
}

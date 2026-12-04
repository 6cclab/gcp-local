package pubsub

// The Schema service, and topics that validate messages against a schema.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// deletedSchema is what a topic's schema becomes when the schema is deleted.
const deletedSchema = "_deleted-schema_"

// Attributes Pub/Sub puts on messages published to a topic with a schema.
const (
	attrSchemaName     = "googclient_schemaname"
	attrSchemaEncoding = "googclient_schemaencoding"
	attrSchemaRevision = "googclient_schemarevisionid"
)

func newRevisionID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func schemaNotFound(name string) error {
	return status.Errorf(codes.NotFound, "Resource not found (resource=%s).", lastSegment(name))
}

// splitRevision splits "projects/p/schemas/s@rev" into the schema and its
// revision ("" when the name has none).
func splitRevision(name string) (string, string) {
	base, rev, _ := strings.Cut(name, "@")
	return base, rev
}

// revisionsLocked returns a schema's revisions, oldest first. Callers hold s.mu.
func (s *Service) revisionsLocked(base string) ([]*pubsubpb.Schema, error) {
	if _, _, err := parseName(base, "schemas"); err != nil {
		return nil, err
	}
	revs, ok := s.schemas[base]
	if !ok {
		return nil, schemaNotFound(base)
	}
	return revs, nil
}

// revisionLocked finds the revision a name selects: its @revision, or the latest.
func (s *Service) revisionLocked(name, revisionID string) (*pubsubpb.Schema, error) {
	base, rev := splitRevision(name)
	if rev == "" {
		rev = revisionID
	}
	revs, err := s.revisionsLocked(base)
	if err != nil {
		return nil, err
	}
	if rev == "" {
		return revs[len(revs)-1], nil
	}
	for _, r := range revs {
		if r.RevisionId == rev {
			return r, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Revision %s of schema %s not found.", rev, lastSegment(base))
}

func schemaView(sc *pubsubpb.Schema, view pubsubpb.SchemaView) *pubsubpb.Schema {
	out := proto.Clone(sc).(*pubsubpb.Schema)
	if view != pubsubpb.SchemaView_FULL {
		out.Definition, out.Configuration = "", nil
	}
	return out
}

func (s *Service) saveRevision(sc *pubsubpb.Schema) error {
	db, err := s.db(strings.Split(sc.Name, "/")[1])
	if err != nil {
		return err
	}
	data, err := protojson.Marshal(sc)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO pubsub_schemas (name, revision_id, spec) VALUES (?, ?, ?)`, sc.Name, sc.RevisionId, string(data))
	return err
}

// addRevisionLocked validates a definition and stores it as the schema's
// newest revision.
func (s *Service) addRevisionLocked(name string, in *pubsubpb.Schema) (*pubsubpb.Schema, error) {
	v, err := compileSchema(in)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	sc := proto.Clone(in).(*pubsubpb.Schema)
	sc.Name, sc.RevisionId = name, newRevisionID()
	sc.RevisionCreateTime = timestamppb.New(s.now())
	if err := s.saveRevision(sc); err != nil {
		return nil, err
	}
	s.schemas[name] = append(s.schemas[name], sc)
	s.validators[name+"@"+sc.RevisionId] = v
	return sc, nil
}

func (s *Service) CreateSchema(_ context.Context, r *pubsubpb.CreateSchemaRequest) (*pubsubpb.Schema, error) {
	if _, err := parseProject(r.GetParent()); err != nil {
		return nil, err
	}
	name := r.GetParent() + "/schemas/" + r.GetSchemaId()
	if _, _, err := parseName(name, "schemas"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.schemas[name]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "Resource already exists in the project (resource=%s).", lastSegment(name))
	}
	sc, err := s.addRevisionLocked(name, r.GetSchema())
	if err != nil {
		return nil, err
	}
	return proto.Clone(sc).(*pubsubpb.Schema), nil
}

func (s *Service) GetSchema(_ context.Context, r *pubsubpb.GetSchemaRequest) (*pubsubpb.Schema, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, err := s.revisionLocked(r.GetName(), "")
	if err != nil {
		return nil, err
	}
	// Unlike lists, a get returns the definition unless BASIC is asked for.
	if r.GetView() == pubsubpb.SchemaView_BASIC {
		return schemaView(sc, r.GetView()), nil
	}
	return schemaView(sc, pubsubpb.SchemaView_FULL), nil
}

func (s *Service) ListSchemas(_ context.Context, r *pubsubpb.ListSchemasRequest) (*pubsubpb.ListSchemasResponse, error) {
	project, err := parseProject(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.schemas))
	for n := range s.schemas {
		names = append(names, n)
	}
	page, next, err := paginate(s.namesIn(project, "schemas", names), r.GetPageSize(), r.GetPageToken())
	if err != nil {
		return nil, err
	}
	res := &pubsubpb.ListSchemasResponse{NextPageToken: next}
	for _, n := range page {
		revs := s.schemas[n]
		res.Schemas = append(res.Schemas, schemaView(revs[len(revs)-1], r.GetView()))
	}
	return res, nil
}

func (s *Service) ListSchemaRevisions(_ context.Context, r *pubsubpb.ListSchemaRevisionsRequest) (*pubsubpb.ListSchemaRevisionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	base, _ := splitRevision(r.GetName())
	revs, err := s.revisionsLocked(base)
	if err != nil {
		return nil, err
	}
	// Newest first; the page token is the last revision ID returned.
	newest := make([]*pubsubpb.Schema, len(revs))
	for i, rev := range revs {
		newest[len(revs)-1-i] = rev
	}
	start := 0
	if tok := r.GetPageToken(); tok != "" {
		start = len(newest) // an unknown token ends the list
		for i, rev := range newest {
			if rev.RevisionId == tok {
				start = i + 1
			}
		}
	}
	size := int(r.GetPageSize())
	if size <= 0 || size > 1000 {
		size = 1000
	}
	end := min(start+size, len(newest))
	res := &pubsubpb.ListSchemaRevisionsResponse{}
	for _, rev := range newest[start:end] {
		res.Schemas = append(res.Schemas, schemaView(rev, r.GetView()))
	}
	if end < len(newest) {
		res.NextPageToken = newest[end-1].RevisionId
	}
	return res, nil
}

func (s *Service) CommitSchema(_ context.Context, r *pubsubpb.CommitSchemaRequest) (*pubsubpb.Schema, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	base, _ := splitRevision(r.GetName())
	revs, err := s.revisionsLocked(base)
	if err != nil {
		return nil, err
	}
	in := r.GetSchema()
	if in.GetType() != revs[0].Type {
		return nil, status.Errorf(codes.InvalidArgument, "A new revision keeps the schema's type, %s.", revs[0].Type)
	}
	sc, err := s.addRevisionLocked(base, in)
	if err != nil {
		return nil, err
	}
	return proto.Clone(sc).(*pubsubpb.Schema), nil
}

// RollbackSchema makes a new revision with an older revision's definition.
func (s *Service) RollbackSchema(_ context.Context, r *pubsubpb.RollbackSchemaRequest) (*pubsubpb.Schema, error) {
	if r.GetRevisionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "revision_id is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	base, _ := splitRevision(r.GetName())
	target, err := s.revisionLocked(base, r.GetRevisionId())
	if err != nil {
		return nil, err
	}
	sc, err := s.addRevisionLocked(base, target)
	if err != nil {
		return nil, err
	}
	return proto.Clone(sc).(*pubsubpb.Schema), nil
}

func (s *Service) DeleteSchemaRevision(_ context.Context, r *pubsubpb.DeleteSchemaRevisionRequest) (*pubsubpb.Schema, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	target, err := s.revisionLocked(r.GetName(), r.GetRevisionId())
	if err != nil {
		return nil, err
	}
	base := target.Name
	revs := s.schemas[base]
	if len(revs) == 1 {
		return nil, status.Errorf(codes.FailedPrecondition, "Revision %s is the only revision of schema %s. Delete the schema instead.", target.RevisionId, lastSegment(base))
	}
	db, err := s.db(strings.Split(base, "/")[1])
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM pubsub_schemas WHERE name = ? AND revision_id = ?`, base, target.RevisionId); err != nil {
		return nil, err
	}
	kept := revs[:0:0]
	for _, rev := range revs {
		if rev != target {
			kept = append(kept, rev)
		}
	}
	s.schemas[base] = kept
	delete(s.validators, base+"@"+target.RevisionId)
	return proto.Clone(kept[len(kept)-1]).(*pubsubpb.Schema), nil
}

// DeleteSchema deletes every revision. Topics that used the schema keep
// working, with their schema set to "_deleted-schema_".
func (s *Service) DeleteSchema(_ context.Context, r *pubsubpb.DeleteSchemaRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	base, _ := splitRevision(r.GetName())
	revs, err := s.revisionsLocked(base)
	if err != nil {
		return nil, err
	}
	db, err := s.db(strings.Split(base, "/")[1])
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM pubsub_schemas WHERE name = ?`, base); err != nil {
		return nil, err
	}
	for _, t := range s.topics {
		if t.GetSchemaSettings().GetSchema() == base {
			t.SchemaSettings.Schema = deletedSchema
			if err := s.saveSpec("pubsub_topics", t.Name, t); err != nil {
				return nil, err
			}
		}
	}
	for _, rev := range revs {
		delete(s.validators, base+"@"+rev.RevisionId)
	}
	delete(s.schemas, base)
	if err := s.deletePolicy(base); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) ValidateSchema(_ context.Context, r *pubsubpb.ValidateSchemaRequest) (*pubsubpb.ValidateSchemaResponse, error) {
	if _, err := parseProject(r.GetParent()); err != nil {
		return nil, err
	}
	if _, err := compileSchema(r.GetSchema()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &pubsubpb.ValidateSchemaResponse{}, nil
}

func (s *Service) ValidateMessage(_ context.Context, r *pubsubpb.ValidateMessageRequest) (*pubsubpb.ValidateMessageResponse, error) {
	if _, err := parseProject(r.GetParent()); err != nil {
		return nil, err
	}
	var v validator
	if inline := r.GetSchema(); inline != nil {
		var err error
		if v, err = compileSchema(inline); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	} else {
		s.mu.Lock()
		sc, err := s.revisionLocked(r.GetName(), "")
		if err == nil {
			v, err = s.validatorLocked(sc)
		}
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	if err := v.validate(r.GetMessage(), r.GetEncoding()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &pubsubpb.ValidateMessageResponse{}, nil
}

// validatorLocked returns a revision's compiled validator, compiling it once
// (after a restart, say). Callers hold s.mu.
func (s *Service) validatorLocked(sc *pubsubpb.Schema) (validator, error) {
	key := sc.Name + "@" + sc.RevisionId
	if v, ok := s.validators[key]; ok {
		return v, nil
	}
	v, err := compileSchema(sc)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	s.validators[key] = v
	return v, nil
}

// ---- Topics with a schema ----

// checkSchemaSettingsLocked validates a topic's schema_settings on create and
// update. A topic whose schema was deleted may keep "_deleted-schema_".
func (s *Service) checkSchemaSettingsLocked(t *pubsubpb.Topic) error {
	ss := t.GetSchemaSettings()
	if ss == nil || ss.Schema == deletedSchema {
		return nil
	}
	revs, err := s.revisionsLocked(ss.Schema)
	if err != nil {
		return err
	}
	if ss.Encoding != pubsubpb.Encoding_JSON && ss.Encoding != pubsubpb.Encoding_BINARY {
		return status.Error(codes.InvalidArgument, "schema_settings.encoding must be JSON or BINARY.")
	}
	for field, id := range map[string]string{"first_revision_id": ss.FirstRevisionId, "last_revision_id": ss.LastRevisionId} {
		if id != "" && revisionIndex(revs, id) < 0 {
			return status.Errorf(codes.InvalidArgument, "schema_settings.%s: schema %s has no revision %s.", field, lastSegment(ss.Schema), id)
		}
	}
	if f, l := revisionIndex(revs, ss.FirstRevisionId), revisionIndex(revs, ss.LastRevisionId); f >= 0 && l >= 0 && f > l {
		return status.Error(codes.InvalidArgument, "schema_settings.first_revision_id is newer than last_revision_id.")
	}
	return nil
}

func revisionIndex(revs []*pubsubpb.Schema, id string) int {
	for i, r := range revs {
		if r.RevisionId == id {
			return i
		}
	}
	return -1
}

// validatePublishLocked checks messages against the topic's schema, trying the
// newest allowed revision first, and returns copies carrying the
// googclient_schema* attributes. Topics without a schema return msgs as is.
func (s *Service) validatePublishLocked(t *pubsubpb.Topic, msgs []*pubsubpb.PubsubMessage) ([]*pubsubpb.PubsubMessage, error) {
	ss := t.GetSchemaSettings()
	if ss == nil || ss.Schema == deletedSchema {
		return msgs, nil
	}
	revs, err := s.revisionsLocked(ss.Schema)
	if err != nil {
		return nil, err
	}
	lo, hi := 0, len(revs)-1
	if i := revisionIndex(revs, ss.FirstRevisionId); i >= 0 {
		lo = i
	}
	if i := revisionIndex(revs, ss.LastRevisionId); i >= 0 {
		hi = i
	}
	out := make([]*pubsubpb.PubsubMessage, len(msgs))
	for i, m := range msgs {
		var firstErr error
		var used string
		for j := hi; j >= lo && used == ""; j-- {
			v, err := s.validatorLocked(revs[j])
			if err != nil {
				return nil, err
			}
			if err := v.validate(m.GetData(), ss.Encoding); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			used = revs[j].RevisionId
		}
		if used == "" {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid data in message: %v.", firstErr)
		}
		c := proto.Clone(m).(*pubsubpb.PubsubMessage)
		if c.Attributes == nil {
			c.Attributes = map[string]string{}
		}
		c.Attributes[attrSchemaName] = ss.Schema
		c.Attributes[attrSchemaEncoding] = ss.Encoding.String()
		c.Attributes[attrSchemaRevision] = used
		out[i] = c
	}
	return out, nil
}

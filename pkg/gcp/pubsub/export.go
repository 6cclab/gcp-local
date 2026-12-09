package pubsub

// Export subscriptions write messages to BigQuery, Bigtable or Cloud Storage. A message is
// acknowledged once it is written. One that can't be written is nacked and
// comes back after the retry backoff, and the subscription's config reports
// why in its state.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/hamba/avro/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

// BigQuery is the tables BigQuery subscriptions write to. Tables are named
// project.dataset.table; a missing one is bigquery.ErrTableNotFound, and one
// that refuses the rows wraps bigquery.ErrRowsRejected.
type BigQuery interface {
	TableColumns(ctx context.Context, table string) ([]bigquery.Column, error)
	InsertRows(ctx context.Context, table string, rows []map[string]any) error
}

// ErrNotFound is what an ObjectStore answers for a bucket that doesn't exist.
var ErrNotFound = errors.New("not found")

// ObjectStore is where Cloud Storage subscriptions write.
type ObjectStore interface {
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

// SetBigQuery connects BigQuery subscriptions to a BigQuery service. With
// none (the default), their messages wait in the subscription.
func (s *Service) SetBigQuery(b BigQuery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bq = b
	s.notifyLocked()
}

// SetStorage connects Cloud Storage subscriptions to a Cloud Storage service.
func (s *Service) SetStorage(o ObjectStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store = o
	s.notifyLocked()
}

// batch is the messages a Cloud Storage subscription has leased for its next
// object; start is when the object began, which names it.
type batch struct {
	start time.Time
	msgs  []*pubsubpb.ReceivedMessage
	bytes int64
}

func (b *batch) full(c *pubsubpb.CloudStorageConfig) bool {
	return (c.MaxBytes > 0 && b.bytes >= c.MaxBytes) || (c.MaxMessages > 0 && int64(len(b.msgs)) >= c.MaxMessages)
}

func fileDuration(c *pubsubpb.CloudStorageConfig) time.Duration {
	if c.MaxDuration == nil {
		return defaultFileDuration
	}
	return c.MaxDuration.AsDuration()
}

type exportState int

const (
	stateKeep exportState = iota
	stateActive
	stateNotFound
	stateSchemaMismatch
	statePermissionDenied
	stateAppProfileMisconfigured
)

// exportJob is messages to write for one subscription.
type exportJob struct {
	sub      *pubsubpb.Subscription // immutable job configuration
	source   *pubsubpb.Subscription // used to discard results for replaced configurations
	msgs     []*pubsubpb.ReceivedMessage
	start    time.Time
	decode   func(*pubsubpb.PubsubMessage) (any, error) // the topic's schema, if used
	avro     avro.Schema                                // its Avro schema, for files
	setupErr error
	bq       BigQuery
	store    ObjectStore
	bt       Bigtable
	allowed  func(member, permission, resource string) bool
}

// exportResult is what a job did: ack IDs to ack and to nack, and the state
// it found.
type exportResult struct {
	acked, nacked []string
	state         exportState
}

func ackIDs(msgs []*pubsubpb.ReceivedMessage) []string {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.AckId
	}
	return ids
}

// exportPullError is what pulling an export subscription answers.
func exportPullError(sub *pubsubpb.Subscription) error {
	return status.Errorf(codes.FailedPrecondition, "Subscription %s writes its messages to %s. It can't be pulled; read them there.", lastSegment(sub.Name), exportKind(sub))
}

// checkExportTopicLocked checks what a subscription's export needs of its
// topic. Callers hold s.mu.
func (s *Service) checkExportTopicLocked(sub *pubsubpb.Subscription) error {
	useTopic := sub.GetBigqueryConfig().GetUseTopicSchema() || sub.GetCloudStorageConfig().GetAvroConfig().GetUseTopicSchema()
	if !useTopic {
		return nil
	}
	ss := s.topics[sub.Topic].GetSchemaSettings()
	if ss == nil || ss.Schema == deletedSchema {
		return status.Errorf(codes.InvalidArgument, "Topic %s has no schema. Attach a schema to the topic, or turn use_topic_schema off.", lastSegment(sub.Topic))
	}
	if cfg := sub.GetCloudStorageConfig().GetAvroConfig(); cfg.GetUseTopicSchema() {
		_, schema, err := s.topicDecoderLocked(sub.Topic, true)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		if _, err := avroOutputSchema(cfg, schema); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	return nil
}

// topicDecoderLocked decodes messages by the topic's schema: the revision a
// message names, else the newest that fits. schema is the newest revision's
// when it's Avro. Callers hold s.mu.
func (s *Service) topicDecoderLocked(topic string, forAvro bool) (decode func(*pubsubpb.PubsubMessage) (any, error), schema avro.Schema, err error) {
	ss := s.topics[topic].GetSchemaSettings()
	if ss == nil || ss.Schema == deletedSchema {
		return nil, nil, errors.New("the topic has no schema")
	}
	revs, err := s.revisionsLocked(ss.Schema)
	if err != nil {
		return nil, nil, err
	}
	vals := map[string]validator{}
	var order []string
	for i := len(revs) - 1; i >= 0; i-- {
		v, err := s.validatorLocked(revs[i])
		if err != nil {
			return nil, nil, err
		}
		vals[revs[i].RevisionId] = v
		order = append(order, revs[i].RevisionId)
	}
	latest, protoTopic := vals[order[0]].(protoValidator)
	if av, ok := vals[order[0]].(avroValidator); ok {
		schema = av.schema
	} else if protoTopic && forAvro {
		schema, err = protoAvroSchema(latest.msg)
		if err != nil {
			return nil, nil, err
		}
	}
	enc := ss.Encoding
	decodeValue := func(v validator, data []byte) (any, error) {
		if !protoTopic || !forAvro {
			return v.decode(data, enc)
		}
		m, err := v.(protoValidator).decodeMessage(data, enc)
		if err != nil {
			return nil, err
		}
		if m.Descriptor() != latest.msg {
			// Project compatible older revisions onto the file's writer schema.
			wire, err := proto.Marshal(m)
			if err != nil {
				return nil, err
			}
			m, err = latest.decodeMessage(wire, pubsubpb.Encoding_BINARY)
			if err != nil {
				return nil, err
			}
		}
		return protoAvroRecord(m)
	}
	return func(m *pubsubpb.PubsubMessage) (any, error) {
		if v, ok := vals[m.Attributes[attrSchemaRevision]]; ok {
			return decodeValue(v, m.Data)
		}
		var first error
		for _, id := range order {
			v, err := decodeValue(vals[id], m.Data)
			if err == nil {
				return v, nil
			}
			if first == nil {
				first = err
			}
		}
		return nil, first
	}, schema, nil
}

func (v avroValidator) decode(data []byte, enc pubsubpb.Encoding) (any, error) {
	if enc == pubsubpb.Encoding_BINARY {
		var out any
		err := avro.Unmarshal(v.schema, data, &out)
		return out, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var val any
	if err := d.Decode(&val); err != nil {
		return nil, err
	}
	return jsonToAvro(v.schema, val)
}

func (v protoValidator) decodeMessage(data []byte, enc pubsubpb.Encoding) (*dynamicpb.Message, error) {
	m := dynamicpb.NewMessage(v.msg)
	var err error
	if enc == pubsubpb.Encoding_BINARY {
		err = proto.Unmarshal(data, m)
	} else {
		err = protojson.Unmarshal(data, m)
	}
	return m, err
}

func (v protoValidator) decode(data []byte, enc pubsubpb.Encoding) (any, error) {
	m, err := v.decodeMessage(data, enc)
	if err != nil {
		return nil, err
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true, UseEnumNumbers: true}.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// exportLoop delivers the messages of export subscriptions.
func (s *Service) exportLoop(ctx context.Context) {
	defer close(s.exportDone)
	for {
		var jobs []*exportJob
		var next time.Time
		s.mu.Lock()
		now := s.now()
		_, _ = s.expireSubscriptionsLocked()
		for name := range s.batches {
			if sub, ok := s.subs[name]; !ok || sub.CloudStorageConfig == nil {
				delete(s.batches, name)
			}
		}
		for _, sub := range s.subs {
			if !isExport(sub) || sub.Detached {
				continue
			}
			j, nr := s.collectLocked(sub, now)
			jobs = append(jobs, j...)
			if !nr.IsZero() && (next.IsZero() || nr.Before(next)) {
				next = nr
			}
		}
		changed := s.changed
		s.mu.Unlock()

		for _, j := range jobs {
			s.finishExport(j, s.runExport(ctx, j))
		}
		if len(jobs) > 0 {
			continue
		}
		if !waitForChange(ctx, changed, nil, next, now) {
			return
		}
	}
}

// collectLocked leases a subscription's messages and returns the jobs that
// are due, and when the next one will be. Callers hold s.mu.
func (s *Service) collectLocked(sub *pubsubpb.Subscription, now time.Time) ([]*exportJob, time.Time) {
	ack := time.Duration(sub.AckDeadlineSeconds) * time.Second

	if sub.BigqueryConfig != nil || sub.BigtableConfig != nil {
		if (sub.BigqueryConfig != nil && s.bq == nil) || (sub.BigtableConfig != nil && s.bt == nil) {
			return nil, time.Time{}
		}
		msgs, next, err := s.leaseLocked(sub, 100, ack)
		if err != nil || len(msgs) == 0 {
			return nil, next
		}
		return []*exportJob{s.exportJobLocked(sub, msgs, now)}, next
	}
	c := sub.CloudStorageConfig
	if s.store == nil {
		return nil, time.Time{}
	}
	msgs, next, err := s.leaseLocked(sub, 1000, fileDuration(c)+ack)
	if err != nil {
		return nil, next
	}
	var jobs []*exportJob
	b := s.batches[sub.Name]
	for _, m := range msgs {
		if b == nil {
			b = &batch{start: now}
			s.batches[sub.Name] = b
		}
		b.msgs = append(b.msgs, m)
		b.bytes += int64(len(m.Message.Data)) + 1
		if b.full(c) {
			jobs = append(jobs, s.exportJobLocked(sub, b.msgs, b.start))
			b = nil
			delete(s.batches, sub.Name)
		}
	}
	if b != nil {
		if due := b.start.Add(fileDuration(c)); !due.After(now) {
			jobs = append(jobs, s.exportJobLocked(sub, b.msgs, b.start))
			delete(s.batches, sub.Name)
		} else if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return jobs, next
}

func (s *Service) exportJobLocked(sub *pubsubpb.Subscription, msgs []*pubsubpb.ReceivedMessage, start time.Time) *exportJob {
	j := &exportJob{
		sub: proto.Clone(sub).(*pubsubpb.Subscription), source: sub, msgs: msgs, start: start,
		bq: s.bq, store: s.store, bt: s.bt, allowed: s.exportAllowed,
	}
	if sub.GetBigqueryConfig().GetUseTopicSchema() || sub.GetCloudStorageConfig().GetAvroConfig().GetUseTopicSchema() {
		j.decode, j.avro, j.setupErr = s.topicDecoderLocked(sub.Topic, sub.CloudStorageConfig != nil)
	}
	return j
}

// runExport writes a job's messages. It holds no lock: the services it
// writes to may call back into Pub/Sub.
func (s *Service) runExport(ctx context.Context, j *exportJob) exportResult {
	all := ackIDs(j.msgs)
	fail := func(st exportState) exportResult { return exportResult{nacked: all, state: st} }
	if c := j.sub.BigtableConfig; c != nil {
		return runBigtable(ctx, j, c)
	}
	if c := j.sub.BigqueryConfig; c != nil {
		parts := strings.Split(c.Table, ".")
		resource := "projects/" + parts[0] + "/datasets/" + parts[1] + "/tables/" + parts[2]
		if !j.canWrite(c.ServiceAccountEmail, "bigquery.tables.updateData", resource) {
			return fail(statePermissionDenied)
		}
		return s.runBigQuery(ctx, j, c)
	}
	c := j.sub.CloudStorageConfig
	if !j.canWrite(c.ServiceAccountEmail, "storage.objects.create", "projects/_/buckets/"+c.Bucket) {
		return fail(statePermissionDenied)
	}
	if j.setupErr != nil {
		return fail(stateSchemaMismatch)
	}
	pm := make([]*pubsubpb.PubsubMessage, len(j.msgs))
	for i, m := range j.msgs {
		pm[i] = m.Message
	}
	var body []byte
	contentType := "text/plain"
	if av := c.GetAvroConfig(); av != nil {
		var err error
		body, err = avroFile(j.sub.Name, av, pm, j.avroIf(av.UseTopicSchema), j.decode)
		if err != nil {
			return fail(stateSchemaMismatch)
		}
		contentType = "application/avro"
	} else {
		body = textFile(pm)
	}
	id := make([]byte, 8)
	rand.Read(id)
	err := j.store.WriteObject(c.Bucket, objectName(c, j.start, hex.EncodeToString(id)), contentType, bytes.NewReader(body))
	switch {
	case errors.Is(err, ErrNotFound):
		return fail(stateNotFound)
	case err != nil:
		return fail(stateKeep)
	}
	return exportResult{acked: all, state: stateActive}
}

func (j *exportJob) avroIf(use bool) avro.Schema {
	if use {
		return j.avro
	}
	return nil
}

func (s *Service) runBigQuery(ctx context.Context, j *exportJob, c *pubsubpb.BigQueryConfig) exportResult {
	all := ackIDs(j.msgs)
	if j.setupErr != nil {
		return exportResult{nacked: all, state: stateSchemaMismatch}
	}
	cols, err := j.bq.TableColumns(ctx, c.Table)
	if err != nil {
		st := stateKeep
		if errors.Is(err, bigquery.ErrTableNotFound) {
			st = stateNotFound
		}
		return exportResult{nacked: all, state: st}
	}
	res := exportResult{state: stateActive}
	var rows []map[string]any
	var rowIDs []string
	for _, m := range j.msgs {
		var fields map[string]any
		var err error
		switch {
		case c.UseTopicSchema:
			var v any
			if v, err = j.decode(m.Message); err == nil {
				fields, err = asJSONObject(v)
			}
		case c.UseTableSchema:
			d := json.NewDecoder(bytes.NewReader(m.Message.Data))
			d.UseNumber()
			err = d.Decode(&fields)
		}
		var row map[string]any
		if err == nil {
			row, err = bqRow(c, j.sub.Name, cols, m.Message, fields)
		}
		if err != nil {
			res.nacked = append(res.nacked, m.AckId)
			res.state = stateSchemaMismatch
			continue
		}
		rows, rowIDs = append(rows, row), append(rowIDs, m.AckId)
	}
	if len(rows) == 0 {
		return res
	}
	if err := j.bq.InsertRows(ctx, c.Table, rows); err != nil {
		res.nacked = append(res.nacked, rowIDs...)
		switch {
		case errors.Is(err, bigquery.ErrTableNotFound):
			res.state = stateNotFound
		case errors.Is(err, bigquery.ErrRowsRejected):
			res.state = stateSchemaMismatch
		case res.state == stateActive:
			res.state = stateKeep
		}
		return res
	}
	res.acked = rowIDs
	return res
}

// finishExport acks what a job wrote, nacks the rest (they come back after
// the retry backoff) and records the state.
func (s *Service) finishExport(j *exportJob, res exportResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := j.sub.Name
	if len(res.acked) > 0 {
		s.ackLocked(name, res.acked)
	}
	if len(res.nacked) > 0 {
		s.modifyLocked(name, res.nacked, 0, true)
	}
	cur := s.subs[name]
	if cur == nil || cur != j.source || cur.Topic != j.sub.Topic || res.state == stateKeep {
		return
	}
	next := proto.Clone(cur).(*pubsubpb.Subscription)
	if c := next.BigqueryConfig; c != nil {
		c.State = map[exportState]pubsubpb.BigQueryConfig_State{
			stateActive: pubsubpb.BigQueryConfig_ACTIVE, stateNotFound: pubsubpb.BigQueryConfig_NOT_FOUND,
			stateSchemaMismatch: pubsubpb.BigQueryConfig_SCHEMA_MISMATCH, statePermissionDenied: pubsubpb.BigQueryConfig_PERMISSION_DENIED}[res.state]
	}
	if c := next.CloudStorageConfig; c != nil {
		c.State = map[exportState]pubsubpb.CloudStorageConfig_State{
			stateActive: pubsubpb.CloudStorageConfig_ACTIVE, stateNotFound: pubsubpb.CloudStorageConfig_NOT_FOUND,
			stateSchemaMismatch: pubsubpb.CloudStorageConfig_SCHEMA_MISMATCH, statePermissionDenied: pubsubpb.CloudStorageConfig_PERMISSION_DENIED}[res.state]
	}
	if c := next.BigtableConfig; c != nil {
		c.State = map[exportState]pubsubpb.BigtableConfig_State{
			stateActive: pubsubpb.BigtableConfig_ACTIVE, stateNotFound: pubsubpb.BigtableConfig_NOT_FOUND,
			stateSchemaMismatch: pubsubpb.BigtableConfig_SCHEMA_MISMATCH, statePermissionDenied: pubsubpb.BigtableConfig_PERMISSION_DENIED,
			stateAppProfileMisconfigured: pubsubpb.BigtableConfig_APP_PROFILE_MISCONFIGURED,
		}[res.state]
	}
	if proto.Equal(cur, next) {
		return
	}
	if err := s.saveSpec("pubsub_subscriptions", name, next); err != nil {
		log.Printf("pubsub: save export state for %s: %v", name, err)
		return
	}
	cur.BigqueryConfig, cur.CloudStorageConfig, cur.BigtableConfig =
		next.BigqueryConfig, next.CloudStorageConfig, next.BigtableConfig
}

// flushBatches writes the objects Cloud Storage subscriptions have begun. It
// runs when the service closes, after the loop has ended.
func (s *Service) flushBatches() {
	s.mu.Lock()
	var jobs []*exportJob
	for name, b := range s.batches {
		if sub, ok := s.subs[name]; ok && sub.CloudStorageConfig != nil && s.store != nil && len(b.msgs) > 0 {
			jobs = append(jobs, s.exportJobLocked(sub, b.msgs, b.start))
		}
	}
	s.batches = map[string]*batch{}
	s.mu.Unlock()
	for _, j := range jobs {
		s.finishExport(j, s.runExport(context.Background(), j))
	}
}

// SetExportAuthorizer connects IAM checks for explicitly configured export identities.
func (s *Service) SetExportAuthorizer(allowed func(member, permission, resource string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exportAllowed = allowed
	s.notifyLocked()
}

func (j *exportJob) canWrite(email, permission, resource string) bool {
	return email == "" || j.allowed == nil || j.allowed("serviceAccount:"+email, permission, resource)
}

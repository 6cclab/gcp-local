package pubsub

// Export subscriptions: messages go to a BigQuery table, or are batched into
// Cloud Storage objects, instead of being pulled or pushed. A message is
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
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/hamba/avro/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"

	"gcp-local/pkg/gcp/bigquery"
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
)

// exportJob is messages to write for one subscription.
type exportJob struct {
	sub      *pubsubpb.Subscription // a copy
	msgs     []*pubsubpb.ReceivedMessage
	start    time.Time
	decode   func(*pubsubpb.PubsubMessage) (any, error) // the topic's schema, if used
	avro     avro.Schema                                // its Avro schema, for files
	setupErr error
	bq       BigQuery
	store    ObjectStore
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
	if sub.CloudStorageConfig != nil {
		revs, err := s.revisionsLocked(ss.Schema)
		if err != nil {
			return err
		}
		if revs[len(revs)-1].Type != pubsubpb.Schema_AVRO {
			return status.Error(codes.Unimplemented, "gcp-local writes Avro files from an Avro topic schema only.")
		}
	}
	return nil
}

// topicDecoderLocked decodes messages by the topic's schema: the revision a
// message names, else the newest that fits. schema is the newest revision's
// when it's Avro. Callers hold s.mu.
func (s *Service) topicDecoderLocked(topic string) (decode func(*pubsubpb.PubsubMessage) (any, error), schema avro.Schema, err error) {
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
	if av, ok := vals[order[0]].(avroValidator); ok {
		schema = av.schema
	}
	enc := ss.Encoding
	return func(m *pubsubpb.PubsubMessage) (any, error) {
		if v, ok := vals[m.Attributes[attrSchemaRevision]]; ok {
			return v.decode(m.Data, enc)
		}
		var first error
		for _, id := range order {
			v, err := vals[id].decode(m.Data, enc)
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

func (v protoValidator) decode(data []byte, enc pubsubpb.Encoding) (any, error) {
	m := dynamicpb.NewMessage(v.msg)
	var err error
	if enc == pubsubpb.Encoding_BINARY {
		err = proto.Unmarshal(data, m)
	} else {
		err = protojson.Unmarshal(data, m)
	}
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
	job := func(msgs []*pubsubpb.ReceivedMessage, start time.Time) *exportJob {
		j := &exportJob{sub: proto.Clone(sub).(*pubsubpb.Subscription), msgs: msgs, start: start, bq: s.bq, store: s.store}
		if sub.GetBigqueryConfig().GetUseTopicSchema() || sub.GetCloudStorageConfig().GetAvroConfig().GetUseTopicSchema() {
			j.decode, j.avro, j.setupErr = s.topicDecoderLocked(sub.Topic)
		}
		return j
	}
	if c := sub.BigqueryConfig; c != nil {
		if s.bq == nil {
			return nil, time.Time{}
		}
		msgs, next, err := s.leaseLocked(sub, 100, ack)
		if err != nil || len(msgs) == 0 {
			return nil, next
		}
		return []*exportJob{job(msgs, now)}, next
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
			jobs = append(jobs, job(b.msgs, b.start))
			b = nil
			delete(s.batches, sub.Name)
		}
	}
	if b != nil {
		if due := b.start.Add(fileDuration(c)); !due.After(now) {
			jobs = append(jobs, job(b.msgs, b.start))
			delete(s.batches, sub.Name)
		} else if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return jobs, next
}

// runExport writes a job's messages. It holds no lock: the services it
// writes to may call back into Pub/Sub.
func (s *Service) runExport(ctx context.Context, j *exportJob) exportResult {
	all := ackIDs(j.msgs)
	fail := func(st exportState) exportResult { return exportResult{nacked: all, state: st} }
	if c := j.sub.BigqueryConfig; c != nil {
		return s.runBigQuery(ctx, j, c)
	}
	c := j.sub.CloudStorageConfig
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
	cur, ok := s.subs[name]
	if !ok || res.state == stateKeep {
		return
	}
	if c := cur.BigqueryConfig; c != nil {
		c.State = map[exportState]pubsubpb.BigQueryConfig_State{
			stateActive: pubsubpb.BigQueryConfig_ACTIVE, stateNotFound: pubsubpb.BigQueryConfig_NOT_FOUND,
			stateSchemaMismatch: pubsubpb.BigQueryConfig_SCHEMA_MISMATCH}[res.state]
	}
	if c := cur.CloudStorageConfig; c != nil {
		c.State = map[exportState]pubsubpb.CloudStorageConfig_State{
			stateActive: pubsubpb.CloudStorageConfig_ACTIVE, stateNotFound: pubsubpb.CloudStorageConfig_NOT_FOUND,
			stateSchemaMismatch: pubsubpb.CloudStorageConfig_SCHEMA_MISMATCH}[res.state]
	}
}

// flushBatches writes the objects Cloud Storage subscriptions have begun. It
// runs when the service closes, after the loop has ended.
func (s *Service) flushBatches() {
	s.mu.Lock()
	var jobs []*exportJob
	for name, b := range s.batches {
		if sub, ok := s.subs[name]; ok && s.store != nil && len(b.msgs) > 0 {
			j := &exportJob{sub: proto.Clone(sub).(*pubsubpb.Subscription), msgs: b.msgs, start: b.start, store: s.store}
			if sub.CloudStorageConfig.GetAvroConfig().GetUseTopicSchema() {
				j.decode, j.avro, j.setupErr = s.topicDecoderLocked(sub.Topic)
			}
			jobs = append(jobs, j)
		}
	}
	s.batches = map[string]*batch{}
	s.mu.Unlock()
	for _, j := range jobs {
		s.finishExport(j, s.runExport(context.Background(), j))
	}
}

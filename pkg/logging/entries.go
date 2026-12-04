package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// purgeEvery is how often old entries are removed from a project, as its
// buckets' retention says.
const purgeEvery = time.Hour

// Write adds entries for local-stack's own services (container output,
// request logs). Entries that can't be written are dropped: logs must
// never stop the service writing them.
func (s *Service) Write(entries ...*loggingpb.LogEntry) {
	s.WriteLogEntries(context.Background(), &loggingpb.WriteLogEntriesRequest{Entries: entries, PartialSuccess: true})
}

// entryMap is an entry as the query language sees it: its JSON form.
func entryMap(e *loggingpb.LogEntry) map[string]any {
	b, err := protojson.Marshal(e)
	if err != nil {
		// A payload of a type local-stack doesn't know: query the rest.
		c := proto.Clone(e).(*loggingpb.LogEntry)
		c.Payload = nil
		b, _ = protojson.Marshal(c)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

// delivery is an entry for a Pub/Sub topic or Cloud Storage bucket, sent
// once the service's lock is released.
type delivery struct {
	dest        destination
	logID       string
	entry       *loggingpb.LogEntry
	partitioned bool // a BigQuery sink's tables are partitioned, not one per day
}

func (s *Service) WriteLogEntries(ctx context.Context, r *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	if len(r.Entries) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The request has no log entries.")
	}
	now := s.opts.Now()
	type prepared struct {
		project, id string
		entry       *loggingpb.LogEntry
	}
	var entries []prepared
	for i, in := range r.Entries {
		e := proto.Clone(in).(*loggingpb.LogEntry)
		if e.LogName == "" {
			e.LogName = r.LogName
		}
		project, id, err := parseLogName(e.LogName)
		if err != nil {
			if r.PartialSuccess {
				continue
			}
			return nil, status.Errorf(codes.InvalidArgument, "Entry %d: %s", i, status.Convert(err).Message())
		}
		e.LogName = logName(project, id)
		if e.Resource == nil {
			e.Resource = proto.Clone(r.Resource).(*monitoredres.MonitoredResource)
		}
		if e.Resource == nil || e.Resource.Type == "" {
			e.Resource = &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": project}}
		}
		for k, v := range r.Labels {
			if _, ok := e.Labels[k]; !ok {
				if e.Labels == nil {
					e.Labels = map[string]string{}
				}
				e.Labels[k] = v
			}
		}
		if e.Timestamp == nil {
			e.Timestamp = timestamppb.New(now)
		}
		e.ReceiveTimestamp = timestamppb.New(now)
		if e.InsertId == "" {
			e.InsertId = randomID()
		}
		entries = append(entries, prepared{project, id, e})
	}
	if r.DryRun {
		return &loggingpb.WriteLogEntriesResponse{}, nil
	}

	var out []delivery
	s.mu.Lock()
	type route struct {
		sinks      []*loggingpb.LogSink
		exclusions []*loggingpb.LogExclusion
	}
	routes := map[string]*route{}
	for _, p := range entries {
		rt := routes[p.project]
		if rt == nil {
			sinks, err := listLocked(s, p.project, kindSink, "projects/"+p.project+"/sinks/", func() *loggingpb.LogSink { return &loggingpb.LogSink{} })
			if err != nil {
				s.mu.Unlock()
				return nil, err
			}
			excl, err := listLocked(s, p.project, kindExclusion, "projects/"+p.project+"/exclusions/", func() *loggingpb.LogExclusion { return &loggingpb.LogExclusion{} })
			if err != nil {
				s.mu.Unlock()
				return nil, err
			}
			rt = &route{sinks, excl}
			routes[p.project] = rt
			s.purgeLocked(p.project, now)
		}
		m := entryMap(p.entry)
		var landed []string // buckets, as project/bucket
		for _, sink := range rt.sinks {
			if sink.Disabled || !s.matchesLocked(sink.Filter, m) {
				continue
			}
			excluded := false
			for _, x := range sink.Exclusions {
				if !x.Disabled && x.Filter != "" && s.matchesLocked(x.Filter, m) {
					excluded = true
				}
			}
			if sink.Name == defaultID {
				for _, x := range rt.exclusions {
					if !x.Disabled && x.Filter != "" && s.matchesLocked(x.Filter, m) {
						excluded = true
					}
				}
			}
			if excluded {
				continue
			}
			dest, err := parseDestination(sink.Destination)
			if err != nil {
				continue
			}
			switch dest.kind {
			case "bucket":
				if s.storeLocked(dest.name, p.entry) {
					landed = append(landed, dest.name)
				}
			case "pubsub", "storage":
				out = append(out, delivery{dest: dest, logID: p.id, entry: p.entry})
			case "bigquery":
				if s.opts.BigQuery != nil {
					out = append(out, delivery{dest: dest, logID: p.id, entry: p.entry, partitioned: sink.GetBigqueryOptions().GetUsePartitionedTables()})
				}
			}
		}
		if len(landed) > 0 {
			s.tailLocked(p.project, landed, m, p.entry)
		}
	}
	s.mu.Unlock()
	s.deliver(ctx, out)
	return &loggingpb.WriteLogEntriesResponse{}, nil
}

// matchesLocked reports whether an entry matches a filter; one that
// doesn't parse matches nothing.
func (s *Service) matchesLocked(q string, m map[string]any) bool {
	f, err := s.parsedLocked(q)
	return err == nil && (f == nil || f.match(m))
}

// storeLocked keeps an entry in a log bucket, which may be another
// project's. It reports whether the bucket exists.
func (s *Service) storeLocked(bucket string, e *loggingpb.LogEntry) bool {
	project, _, _, err := parseBucketName(bucket)
	if err != nil {
		return false
	}
	b := &loggingpb.LogBucket{}
	if ok, err := s.getLocked(project, kindBucket, bucket, b); !ok || err != nil {
		return false
	}
	db, err := s.db(project)
	if err != nil {
		return false
	}
	raw, err := proto.Marshal(e)
	if err != nil {
		return false
	}
	_, err = db.Exec(`INSERT INTO logging_entries (bucket, log_name, ts, entry) VALUES (?, ?, ?, ?)`, bucket, e.LogName, e.Timestamp.AsTime().UnixNano(), raw)
	return err == nil
}

// purgeLocked removes entries older than their bucket's retention, and
// those of buckets that are gone, at most once per purgeEvery.
func (s *Service) purgeLocked(project string, now time.Time) {
	if last, ok := s.purged[project]; ok && now.Sub(last) < purgeEvery {
		return
	}
	s.purged[project] = now
	buckets, err := listLocked(s, project, kindBucket, "projects/"+project+"/locations/", func() *loggingpb.LogBucket { return &loggingpb.LogBucket{} })
	db, derr := s.db(project)
	if err != nil || derr != nil {
		return
	}
	names := []any{}
	marks := []string{}
	for _, b := range buckets {
		days := b.RetentionDays
		if days <= 0 {
			days = 30
		}
		db.Exec(`DELETE FROM logging_entries WHERE bucket = ? AND ts < ?`, b.Name, now.AddDate(0, 0, -int(days)).UnixNano())
		names = append(names, b.Name)
		marks = append(marks, "?")
	}
	db.Exec(`DELETE FROM logging_entries WHERE bucket NOT IN (`+strings.Join(marks, ",")+`)`, names...)
}

// deliver sends entries to Pub/Sub topics and Cloud Storage buckets, and
// queues those for BigQuery.
// Failures (a topic that's gone) drop the entry, as a sink's errors don't
// reach the writer in Cloud Logging either.
func (s *Service) deliver(ctx context.Context, out []delivery) {
	if b := groupBigQuery(out); len(b) > 0 {
		s.queueBigQuery(b)
	}
	ctx = context.WithoutCancel(ctx)
	for _, d := range out {
		data, err := protojson.Marshal(d.entry)
		if err != nil {
			c := proto.Clone(d.entry).(*loggingpb.LogEntry)
			c.Payload = nil
			data, _ = protojson.Marshal(c)
		}
		switch d.dest.kind {
		case "pubsub":
			if s.opts.PubSub != nil {
				s.opts.PubSub.Publish(ctx, &pubsubpb.PublishRequest{Topic: d.dest.name, Messages: []*pubsubpb.PubsubMessage{{
					Data:       data,
					Attributes: map[string]string{"logging.googleapis.com/timestamp": d.entry.Timestamp.AsTime().UTC().Format(time.RFC3339Nano)},
				}}})
			}
		case "storage":
			if s.opts.Storage != nil {
				s.appendObject(d.dest.name, storageObjectName(d.logID, d.entry), data)
			}
		}
	}
}

// appendObject adds a line to a Cloud Storage sink's file for the hour.
func (s *Service) appendObject(bucket, name string, line []byte) {
	s.sinkMu.Lock()
	defer s.sinkMu.Unlock()
	var buf bytes.Buffer
	if rc, _, err := s.opts.Storage.ReadObject(bucket, name, 0); err == nil {
		io.Copy(&buf, rc)
		rc.Close()
	}
	buf.Write(line)
	buf.WriteByte('\n')
	s.opts.Storage.WriteObject(bucket, name, "application/json", &buf)
}

// ---- Reading ----

// scope is where a read looks: a project's buckets, or one bucket through a
// view.
type scope struct {
	project string
	bucket  string // "" means every bucket in the project
	view    filter
}

func (s *Service) scopeLocked(resource string) (scope, error) {
	if !strings.Contains(resource, "/locations/") {
		project, err := parseProject(resource)
		return scope{project: project}, err
	}
	i := strings.Index(resource, "/views/")
	if i < 0 {
		return scope{}, status.Errorf(codes.InvalidArgument, "Invalid resource name %q: use projects/PROJECT_ID, or a log view: projects/P/locations/L/buckets/B/views/V.", resource)
	}
	project, _, _, err := parseBucketName(resource[:i])
	if err != nil {
		return scope{}, err
	}
	v := &loggingpb.LogView{}
	ok, err := s.getLocked(project, kindView, resource, v)
	if err != nil {
		return scope{}, err
	}
	if !ok {
		return scope{}, status.Errorf(codes.NotFound, "Log view %s not found.", resource)
	}
	f, err := s.parsedLocked(v.Filter)
	if err != nil {
		return scope{}, err
	}
	return scope{project: project, bucket: resource[:i], view: f}, nil
}

func (s *Service) ListLogEntries(_ context.Context, r *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
	resources := r.ResourceNames
	if len(resources) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Name at least one resource to read from, like projects/PROJECT_ID.")
	}
	desc := false
	switch strings.ToLower(strings.Join(strings.Fields(r.OrderBy), " ")) {
	case "", "timestamp", "timestamp asc":
	case "timestamp desc":
		desc = true
	default:
		return nil, status.Errorf(codes.InvalidArgument, "Invalid order_by %q: use \"timestamp asc\" or \"timestamp desc\".", r.OrderBy)
	}
	size := int(r.PageSize)
	if size <= 0 || size > 1000 {
		size = 50
	}
	offset := 0
	if r.PageToken != "" {
		n, err := strconv.Atoi(r.PageToken)
		if err != nil || n < 0 {
			return nil, status.Error(codes.InvalidArgument, "Invalid page token.")
		}
		offset = n
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.parsedLocked(r.Filter)
	if err != nil {
		return nil, err
	}
	type found struct {
		ts    int64
		entry *loggingpb.LogEntry
	}
	var all []found
	seen := map[string]bool{}
	for _, res := range resources {
		sc, err := s.scopeLocked(res)
		if err != nil {
			return nil, err
		}
		db, err := s.db(sc.project)
		if err != nil {
			return nil, err
		}
		q, args := `SELECT ts, entry FROM logging_entries ORDER BY ts, seq`, []any{}
		if sc.bucket != "" {
			q, args = `SELECT ts, entry FROM logging_entries WHERE bucket = ? ORDER BY ts, seq`, []any{sc.bucket}
		}
		rows, err := db.Query(q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ts int64
			var raw []byte
			rows.Scan(&ts, &raw)
			e := &loggingpb.LogEntry{}
			if proto.Unmarshal(raw, e) != nil {
				continue
			}
			// An entry routed to two buckets is read once.
			key := e.LogName + "\x00" + e.InsertId + "\x00" + strconv.FormatInt(ts, 10)
			if seen[key] {
				continue
			}
			m := entryMap(e)
			if (sc.view != nil && !sc.view.match(m)) || (f != nil && !f.match(m)) {
				continue
			}
			seen[key] = true
			all = append(all, found{ts, e})
		}
		rows.Close()
	}
	sort.SliceStable(all, func(i, j int) bool {
		if desc {
			return all[i].ts > all[j].ts
		}
		return all[i].ts < all[j].ts
	})
	resp := &loggingpb.ListLogEntriesResponse{}
	for i := offset; i < len(all) && i < offset+size; i++ {
		resp.Entries = append(resp.Entries, all[i].entry)
	}
	if offset+size < len(all) {
		resp.NextPageToken = strconv.Itoa(offset + size)
	}
	return resp, nil
}

func (s *Service) ListLogs(_ context.Context, r *loggingpb.ListLogsRequest) (*loggingpb.ListLogsResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT DISTINCT log_name FROM logging_entries ORDER BY log_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resp := &loggingpb.ListLogsResponse{}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		resp.LogNames = append(resp.LogNames, n)
	}
	return resp, nil
}

func (s *Service) DeleteLog(_ context.Context, r *loggingpb.DeleteLogRequest) (*emptypb.Empty, error) {
	project, id, err := parseLogName(r.LogName)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`DELETE FROM logging_entries WHERE log_name = ?`, logName(project, id))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.NotFound, "Log %s not found.", id)
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) ListMonitoredResourceDescriptors(context.Context, *loggingpb.ListMonitoredResourceDescriptorsRequest) (*loggingpb.ListMonitoredResourceDescriptorsResponse, error) {
	resp := &loggingpb.ListMonitoredResourceDescriptorsResponse{}
	for _, r := range monitoredResources {
		resp.ResourceDescriptors = append(resp.ResourceDescriptors, &monitoredres.MonitoredResourceDescriptor{
			Name: "monitoredResourceDescriptors/" + r.typ, Type: r.typ, DisplayName: r.name})
	}
	return resp, nil
}

// ---- Tailing ----

// tail is a TailLogEntries stream waiting for entries.
type tail struct {
	scopes     []scope
	filter     filter
	ch         chan *loggingpb.LogEntry
	suppressed int32
}

// tailLocked passes a new entry to the streams it's for. A stream that
// isn't keeping up loses entries, and is told how many.
func (s *Service) tailLocked(project string, buckets []string, m map[string]any, e *loggingpb.LogEntry) {
	for t := range s.tails {
		in := false
		for _, sc := range t.scopes {
			if sc.project != project || (sc.view != nil && !sc.view.match(m)) {
				continue
			}
			for _, b := range buckets {
				if sc.bucket == "" || sc.bucket == b {
					in = true
				}
			}
		}
		if !in || (t.filter != nil && !t.filter.match(m)) {
			continue
		}
		select {
		case t.ch <- e:
		default:
			t.suppressed++
		}
	}
}

func (s *Service) TailLogEntries(stream loggingpb.LoggingServiceV2_TailLogEntriesServer) error {
	r, err := stream.Recv()
	if err != nil {
		return err
	}
	if len(r.ResourceNames) == 0 {
		return status.Error(codes.InvalidArgument, "Name at least one resource to tail, like projects/PROJECT_ID.")
	}
	t := &tail{ch: make(chan *loggingpb.LogEntry, 1000)}
	s.mu.Lock()
	for _, res := range r.ResourceNames {
		sc, err := s.scopeLocked(res)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		t.scopes = append(t.scopes, sc)
	}
	if t.filter, err = s.parsedLocked(r.Filter); err != nil {
		s.mu.Unlock()
		return err
	}
	s.tails[t] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.tails, t)
		s.mu.Unlock()
	}()
	go func() {
		for { // later requests change nothing; read them until the client closes
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case e := <-t.ch:
			resp := &loggingpb.TailLogEntriesResponse{Entries: []*loggingpb.LogEntry{e}}
			for len(resp.Entries) < 100 {
				select {
				case more := <-t.ch:
					resp.Entries = append(resp.Entries, more)
					continue
				default:
				}
				break
			}
			s.mu.Lock()
			if t.suppressed > 0 {
				resp.SuppressionInfo = []*loggingpb.TailLogEntriesResponse_SuppressionInfo{{
					Reason: loggingpb.TailLogEntriesResponse_SuppressionInfo_RATE_LIMIT, SuppressedCount: t.suppressed}}
				t.suppressed = 0
			}
			s.mu.Unlock()
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	}
}

package logging

// Sinks to BigQuery. Each log's entries go to a table named after the log
// (run.googleapis.com/stderr → run_googleapis_com_stderr), with the day
// appended (_20261204) unless the sink uses partitioned tables. Columns are
// the LogEntry's JSON fields; BigQuery's service makes and widens the
// tables. Deliveries run in the background: the first one may wait for the
// emulator to start, and log writes shouldn't.

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// BigQuery is what sinks to BigQuery need.
type BigQuery interface {
	AppendRows(ctx context.Context, dataset, table string, partitioned bool, timeColumns []string, rows []map[string]any) (skipped int, err error)
}

// timeColumns are a row's TIMESTAMP columns; the first partitions a table.
var timeColumns = []string{"timestamp", "receiveTimestamp"}

// bigqueryRows are rows for one table.
type bigqueryRows struct {
	source         routedSink
	dataset, table string
	partitioned    bool
	rows           []map[string]any
}

// sinkTable is the table a log's entry goes to.
func sinkTable(logID string, at time.Time, partitioned bool) string {
	name := columnName(logID)
	if partitioned {
		return name
	}
	return name + "_" + at.UTC().Format("20060102")
}

// columnName is a name BigQuery takes: letters, digits and underscores, not
// starting with a digit.
func columnName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '_'
		}
	}
	if len(b) == 0 || b[0] >= '0' && b[0] <= '9' {
		return "_" + string(b)
	}
	return string(b)
}

// entryRow is an entry as a row: its JSON, with names BigQuery takes
// ("@type" → "_type"). protoPayload is left out: its fields depend on its
// type, which gcp-local has no schemas for.
func entryRow(e *loggingpb.LogEntry) map[string]any {
	if e.GetProtoPayload() != nil {
		e = proto.Clone(e).(*loggingpb.LogEntry)
		e.Payload = nil
	}
	b, err := protojson.Marshal(e)
	if err != nil {
		return nil
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return renameKeys(m).(map[string]any)
}

func renameKeys(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[columnName(k)] = renameKeys(e)
		}
		return out
	case []any:
		for i, e := range x {
			x[i] = renameKeys(e)
		}
	}
	return v
}

// SetBigQuery gives sinks to BigQuery somewhere to deliver: BigQuery's
// service opens after Logging's. Call it before serving.
func (s *Service) SetBigQuery(bq BigQuery) {
	s.bqMu.Lock()
	defer s.bqMu.Unlock()
	s.opts.BigQuery = bq
}

// queueBigQuery hands rows to the delivery goroutine, starting it if need be.
// A full queue drops them, as a sink that can't keep up loses entries.
func (s *Service) queueBigQuery(batches []bigqueryRows) {
	s.bqMu.Lock()
	defer s.bqMu.Unlock()
	if s.bqClosed {
		return
	}
	if s.bqQueue == nil {
		s.bqQueue = make(chan []bigqueryRows, 256)
		go s.deliverBigQuery(s.bqQueue)
	}
	s.bqPending.Add(1)
	select {
	case s.bqQueue <- batches:
	default:
		s.bqPending.Done()
		log.Printf("logging: BigQuery sinks are behind; %d tables' entries were dropped", len(batches))
	}
}

func (s *Service) deliverBigQuery(queue chan []bigqueryRows) {
	for batches := range queue {
		for _, b := range batches {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute) // the first start pulls the image
			skipped, err := s.opts.BigQuery.AppendRows(ctx, b.dataset, b.table, b.partitioned, timeColumns, b.rows)
			cancel()
			if err != nil {
				log.Printf("logging: sink to BigQuery %s, table %s: %v", b.dataset, b.table, err)
				s.recordSinkError(b.source, err)
			} else if skipped > 0 {
				log.Printf("logging: sink to BigQuery %s, table %s: %d entries left out, their fields don't match the table's columns", b.dataset, b.table, skipped)
			}
		}
		s.bqPending.Done()
	}
}

// groupBigQuery puts deliveries to BigQuery into a batch per table, in order.
func groupBigQuery(out []delivery) []bigqueryRows {
	var batches []bigqueryRows
	index := map[string]int{}
	for _, d := range out {
		if d.dest.kind != "bigquery" {
			continue
		}
		row := entryRow(d.entry)
		if row == nil {
			continue
		}
		table := sinkTable(d.logID, d.entry.GetTimestamp().AsTime(), d.partitioned)
		key := sinkKey(d.source.parent, d.source.sink.GetName()) + " " + d.dest.name + " " + table
		i, ok := index[key]
		if !ok {
			i = len(batches)
			index[key] = i
			batches = append(batches, bigqueryRows{source: d.source, dataset: d.dest.name, table: table, partitioned: d.partitioned})
		}
		batches[i].rows = append(batches[i].rows, row)
	}
	return batches
}

// closeBigQuery stops taking deliveries and waits for those queued.
func (s *Service) closeBigQuery() {
	s.bqMu.Lock()
	s.bqClosed = true
	if s.bqQueue != nil {
		close(s.bqQueue)
	}
	s.bqMu.Unlock()
	s.bqPending.Wait()
}

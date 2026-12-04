package lambda

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
	"gcp-local/pkg/aws/sqs"
)

func (s *Service) mapping(db store, c protocol.Caller, op string, in doc) (doc, error) {
	id := in.str("UUID")
	if op == "ListEventSourceMappings" {
		all, err := db.list("mapping", nil)
		if err != nil {
			return nil, err
		}
		var filter functionRef
		if name := in.str("FunctionName"); name != "" {
			filter, err = resolve(c, name, "")
			if err != nil {
				return nil, err
			}
		}
		matches := []doc{}
		for _, m := range all {
			arn := m.str("FunctionArn")
			if filter.name != "" && arn != filter.arn() &&
				(filter.qualifier != "" || !strings.HasPrefix(arn, filter.arn()+":")) {
				continue
			}
			if source := in.str("EventSourceArn"); source != "" && source != m.str("EventSourceArn") {
				continue
			}
			matches = append(matches, m)
		}
		return page(in, "EventSourceMappings", matches)
	}
	var owner string
	current := doc{}
	if op == "CreateEventSourceMapping" {
		id = revision()
		current = doc{"UUID": id, "BatchSize": 10, "MaximumBatchingWindowInSeconds": 0, "FunctionResponseTypes": []string{},
			"State": "Enabled", "StateTransitionReason": "USER_INITIATED", "LastProcessingResult": "No records processed"}
	} else {
		var data []byte
		err := db.db.QueryRow(`SELECT owner,data FROM lambda_resources WHERE region=? AND kind='mapping' AND id=?`, db.region, id).Scan(&owner, &data)
		if err != nil {
			if err == sql.ErrNoRows {
				return nil, missing("Event source mapping not found: " + id)
			}
			return nil, err
		}
		if err := json.Unmarshal(data, &current); err != nil {
			return nil, err
		}
	}
	switch op {
	case "GetEventSourceMapping":
		return current, nil
	case "DeleteEventSourceMapping":
		current["State"] = "Deleting"
		if err := db.remove("tags", mappingTagsOwner(id), ""); err != nil {
			return nil, err
		}
		return current, db.remove("mapping", owner, id)
	}
	target := in.str("FunctionName")
	if target == "" {
		target = current.str("FunctionArn")
	}
	ref, err := resolve(c, target, "")
	if err != nil {
		return nil, err
	}
	if _, err := ref.configuration(db); err != nil {
		return nil, err
	}
	current.merge(in, "UUID", "FunctionName", "Enabled", "Tags")
	current["FunctionArn"] = ref.arn()
	source, err := awslocal.ParseARN(current.str("EventSourceArn"))
	if err != nil {
		return nil, invalid("Invalid event source ARN: %s", current.str("EventSourceArn"))
	}
	switch source.Service {
	case "sqs":
	case "dynamodb":
		if op == "CreateEventSourceMapping" && in["BatchSize"] == nil {
			current["BatchSize"] = 100
		}
		if position := current.str("StartingPosition"); position != "LATEST" && position != "TRIM_HORIZON" {
			return nil, invalid("StartingPosition must be LATEST or TRIM_HORIZON.")
		}
	default:
		return nil, invalid("Unsupported event source service: %s", source.Service)
	}
	if current.integer("BatchSize") < 1 {
		return nil, invalid("BatchSize must be positive.")
	}
	if op == "CreateEventSourceMapping" {
		all, err := db.list("mapping", &ref.name)
		if err != nil {
			return nil, err
		}
		for _, m := range all {
			if m.str("EventSourceArn") == current.str("EventSourceArn") && m.str("FunctionArn") == ref.arn() {
				return nil, conflict("An event source mapping already exists for this function and event source.")
			}
		}
	}
	if enabled, ok := in["Enabled"].(bool); ok {
		current["State"] = "Disabled"
		if enabled {
			current["State"] = "Enabled"
		}
	}
	current["LastModified"] = float64(s.opts.Now().UnixMilli()) / 1000
	current["EventSourceMappingArn"] = awslocal.MakeARN("lambda", c.Region, c.Account, "event-source-mapping:"+id)
	if owner != "" && owner != ref.name {
		_, err = db.db.Exec(`UPDATE lambda_resources SET owner=?,data=? WHERE region=? AND kind='mapping' AND owner=? AND id=?`,
			ref.name, mustJSON(current), db.region, owner, id)
		return current, err
	}
	if err := db.put("mapping", ref.name, id, current); err != nil {
		return nil, err
	}
	if tags := in.obj("Tags"); op == "CreateEventSourceMapping" && len(tags) > 0 {
		if _, err := tagOperation(db, functionRef{name: mappingTagsOwner(id)}, "TagResource", doc{"Tags": map[string]any(tags)}); err != nil {
			return nil, err
		}
	}
	return current, nil
}

// mappingTagsOwner keys a mapping's tags. Function names can't hold a colon,
// so it never matches a function's.
func mappingTagsOwner(id string) string { return "event-source-mapping:" + id }

// Tick processes each mapping once. Its caller controls the polling cadence.
func (s *Service) Tick(ctx context.Context) {
	if !s.begin() {
		return
	}
	defer s.active.Done()
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		log.Printf("lambda: list accounts: %v", err)
		return
	}
	visited := map[string]bool{}
	for _, account := range accounts {
		if ctx.Err() != nil {
			return
		}
		db, err := s.dbs.For(account)
		if err != nil {
			log.Printf("lambda: open account %s: %v", account, err)
			continue
		}
		// Materialize the mappings before invoking any function. Callbacks may write to this database.
		mappings, err := pollMappings(store{db: db})
		if err != nil {
			log.Printf("lambda: list mappings for %s: %v", account, err)
			continue
		}
		for _, m := range mappings {
			if ctx.Err() != nil {
				return
			}
			id := m.str("UUID")
			visited[id] = true
			if m.str("State") != "Enabled" {
				continue
			}
			arn, err := awslocal.ParseARN(m.str("FunctionArn"))
			if err != nil {
				continue
			}
			c := protocol.Caller{Account: account, Region: arn.Region}
			ref, err := resolve(c, m.str("FunctionArn"), "")
			if err != nil {
				continue
			}
			cfg, err := ref.configuration(store{db, arn.Region})
			if isMissing(err) {
				continue
			}
			if err != nil {
				log.Printf("lambda: resolve %s: %v", ref.arn(), err)
				continue
			}
			source, _ := awslocal.ParseARN(m.str("EventSourceArn"))
			switch source.Service {
			case "sqs":
				err = s.pollQueue(ctx, ref, cfg, m)
			case "dynamodb":
				err = s.pollStream(ctx, ref, cfg, m)
			}
			if err != nil {
				log.Printf("lambda: poll mapping %s: %v", id, err)
			}
		}
	}
	for id := range s.cursors {
		if !visited[id] {
			delete(s.cursors, id)
		}
	}
}

func pollMappings(db store) ([]doc, error) {
	rows, err := db.db.Query(`SELECT data FROM lambda_resources WHERE kind='mapping' ORDER BY region,owner,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []doc
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var m doc
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, rows.Err()
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func sqsEvent(arn, region string, messages []sqs.QueueMessage) doc {
	records := make([]doc, 0, len(messages))
	for _, m := range messages {
		attrs := doc{}
		for k, v := range m.MessageAttributes {
			attr := doc{}
			if v.DataType != "" {
				attr["dataType"] = v.DataType
			}
			if v.StringValue != "" || strings.HasPrefix(v.DataType, "String") {
				attr["stringValue"] = v.StringValue
			}
			if v.BinaryValue != nil {
				attr["binaryValue"] = v.BinaryValue
			}
			attr["stringListValues"] = append([]string{}, v.StringListValues...)
			attr["binaryListValues"] = append([][]byte{}, v.BinaryListValues...)
			attrs[k] = attr
		}
		system := m.Attributes
		if system == nil {
			system = map[string]string{}
		}
		records = append(records, doc{"messageId": m.MessageID, "receiptHandle": m.ReceiptHandle, "body": m.Body,
			"attributes": system, "messageAttributes": attrs, "md5OfBody": m.MD5OfBody, "eventSource": "aws:sqs", "eventSourceARN": arn, "awsRegion": region})
	}
	return doc{"Records": records}
}

func streamEvent(arn string, records []doc) doc {
	result := make([]doc, 0, len(records))
	for _, record := range records {
		d := doc{"eventSource": "aws:dynamodb"}
		d.merge(record)
		d["eventSourceARN"] = arn
		result = append(result, d)
	}
	return doc{"Records": result}
}

func (s *Service) pollQueue(ctx context.Context, ref functionRef, cfg, m doc) error {
	if s.opts.Queues == nil {
		return nil
	}
	arn := m.str("EventSourceArn")
	visibility := time.Duration(cfg.integer("Timeout")) * time.Second
	batch, err := s.opts.Queues.ReceiveBatch(ctx, arn, m.integer("BatchSize"), visibility)
	if err != nil || len(batch) == 0 {
		return err
	}
	source, _ := awslocal.ParseARN(arn)
	out, err := s.run(ctx, ref, cfg, mustJSON(sqsEvent(arn, source.Region, batch)), false)
	if err != nil {
		return err
	}
	if out.str("FunctionError") != "" {
		return fmt.Errorf("function %s failed: %s", ref.arn(), out["Payload"])
	}
	failures := map[string]bool{}
	if slices.Contains(stringsOf(m["FunctionResponseTypes"]), "ReportBatchItemFailures") {
		var response struct {
			BatchItemFailures []struct{ ItemIdentifier string }
		}
		if err := json.Unmarshal(out["Payload"].(json.RawMessage), &response); err != nil {
			return fmt.Errorf("invalid batch response: %w", err)
		}
		for _, item := range response.BatchItemFailures {
			if !slices.ContainsFunc(batch, func(m sqs.QueueMessage) bool { return m.MessageID == item.ItemIdentifier }) {
				return fmt.Errorf("invalid batch item identifier %q", item.ItemIdentifier)
			}
			failures[item.ItemIdentifier] = true
		}
	}
	handles := []string{}
	for _, m := range batch {
		if !failures[m.MessageID] {
			handles = append(handles, m.ReceiptHandle)
		}
	}
	if len(handles) == 0 {
		return nil
	}
	return s.opts.Queues.DeleteBatch(ctx, arn, handles)
}

type streamCursor struct {
	shards map[string]*shardCursor
}

type shardCursor struct {
	iterator, sequence, next string
	pending                  []doc
	done                     bool
}

func (s *Service) pollStream(ctx context.Context, ref functionRef, cfg, m doc) error {
	if s.opts.Streams == nil {
		return nil
	}
	arn := m.str("EventSourceArn")
	source, _ := awslocal.ParseARN(arn)
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: source.Account, Region: source.Region, AccessKey: source.Account})
	state := s.cursors[m.str("UUID")]
	if state == nil {
		state = &streamCursor{shards: map[string]*shardCursor{}}
		s.cursors[m.str("UUID")] = state
	}
	var start string
	for {
		req := doc{"StreamArn": arn}
		if start != "" {
			req["ExclusiveStartShardId"] = start
		}
		var description struct {
			StreamDescription struct {
				Shards               []struct{ ShardId string }
				LastEvaluatedShardId string
			}
		}
		if err := s.streamCall(ctx, "DescribeStream", req, &description); err != nil {
			return err
		}
		for _, shard := range description.StreamDescription.Shards {
			if state.shards[shard.ShardId] == nil {
				state.shards[shard.ShardId] = &shardCursor{}
			}
		}
		start = description.StreamDescription.LastEvaluatedShardId
		if start == "" {
			break
		}
	}
	for id, shard := range state.shards {
		if shard.done {
			continue
		}
		if err := s.pollShard(ctx, ref, cfg, m, id, shard); err != nil {
			log.Printf("lambda: stream %s shard %s: %v", arn, id, err)
		}
	}
	return nil
}

func (s *Service) pollShard(ctx context.Context, ref functionRef, cfg, m doc, id string, shard *shardCursor) error {
	arn := m.str("EventSourceArn")
	if shard.iterator == "" {
		req := doc{"StreamArn": arn, "ShardId": id, "ShardIteratorType": m.str("StartingPosition")}
		if shard.sequence != "" {
			req["ShardIteratorType"], req["SequenceNumber"] = "AFTER_SEQUENCE_NUMBER", shard.sequence
		}
		var response struct{ ShardIterator string }
		if err := s.streamCall(ctx, "GetShardIterator", req, &response); err != nil {
			return err
		}
		shard.iterator = response.ShardIterator
	}
	if len(shard.pending) == 0 {
		var response struct {
			Records           []doc
			NextShardIterator string
		}
		err := s.streamCall(ctx, "GetRecords", doc{"ShardIterator": shard.iterator, "Limit": min(m.integer("BatchSize"), 1000)}, &response)
		if err != nil {
			if protocol.AsError(err).Code == "ExpiredIteratorException" {
				shard.iterator = ""
			}
			return err
		}
		shard.pending, shard.next = response.Records, response.NextShardIterator
	}
	if len(shard.pending) > 0 {
		out, err := s.run(ctx, ref, cfg, mustJSON(streamEvent(arn, shard.pending)), false)
		if err != nil {
			return err
		}
		if out.str("FunctionError") != "" {
			return fmt.Errorf("function %s failed: %s", ref.arn(), out["Payload"])
		}
		shard.sequence = shard.pending[len(shard.pending)-1].obj("dynamodb").str("SequenceNumber")
	}
	shard.iterator, shard.pending, shard.done = shard.next, nil, shard.next == ""
	return nil
}

func (s *Service) streamCall(ctx context.Context, op string, req doc, out any) error {
	data, err := s.opts.Streams.CallStreams(ctx, op, mustJSON(req))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

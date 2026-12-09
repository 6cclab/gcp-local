package sqs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type (
	sendIn struct {
		QueueUrl                string          `json:"QueueUrl"`
		MessageBody             string          `json:"MessageBody"`
		DelaySeconds            *int            `json:"DelaySeconds"`
		MessageAttributes       map[string]Attr `json:"MessageAttributes" query:"MessageAttribute,flat,key=Name,value=Value"`
		MessageSystemAttributes map[string]Attr `json:"MessageSystemAttributes" query:"MessageSystemAttribute,flat,key=Name,value=Value"`
		MessageDeduplicationId  string          `json:"MessageDeduplicationId"`
		MessageGroupId          string          `json:"MessageGroupId"`
	}
	sendOut struct {
		MD5OfMessageBody             string `json:"MD5OfMessageBody"`
		MD5OfMessageAttributes       string `json:"MD5OfMessageAttributes,omitempty"`
		MD5OfMessageSystemAttributes string `json:"MD5OfMessageSystemAttributes,omitempty"`
		MessageId                    string `json:"MessageId"`
		SequenceNumber               string `json:"SequenceNumber,omitempty"`
	}
	sendEntry struct {
		Id                      string          `json:"Id"`
		MessageBody             string          `json:"MessageBody"`
		DelaySeconds            *int            `json:"DelaySeconds"`
		MessageAttributes       map[string]Attr `json:"MessageAttributes" query:"MessageAttribute,flat,key=Name,value=Value"`
		MessageSystemAttributes map[string]Attr `json:"MessageSystemAttributes" query:"MessageSystemAttribute,flat,key=Name,value=Value"`
		MessageDeduplicationId  string          `json:"MessageDeduplicationId"`
		MessageGroupId          string          `json:"MessageGroupId"`
	}
	sendBatchIn struct {
		QueueUrl string      `json:"QueueUrl"`
		Entries  []sendEntry `json:"Entries" query:"SendMessageBatchRequestEntry,flat"`
	}
	sendResultEntry struct {
		Id                           string `json:"Id"`
		MessageId                    string `json:"MessageId"`
		MD5OfMessageBody             string `json:"MD5OfMessageBody"`
		MD5OfMessageAttributes       string `json:"MD5OfMessageAttributes,omitempty"`
		MD5OfMessageSystemAttributes string `json:"MD5OfMessageSystemAttributes,omitempty"`
		SequenceNumber               string `json:"SequenceNumber,omitempty"`
	}
	batchError struct {
		Id          string `json:"Id"`
		SenderFault bool   `json:"SenderFault"`
		Code        string `json:"Code"`
		Message     string `json:"Message,omitempty"`
	}
	sendBatchOut struct {
		Successful []sendResultEntry `json:"Successful" query:"SendMessageBatchResultEntry,flat"`
		Failed     []batchError      `json:"Failed" query:"BatchResultErrorEntry,flat"`
	}

	// Message is a received message.
	Message struct {
		MessageId              string            `json:"MessageId"`
		ReceiptHandle          string            `json:"ReceiptHandle"`
		MD5OfBody              string            `json:"MD5OfBody"`
		Body                   string            `json:"Body"`
		Attributes             map[string]string `json:"Attributes,omitempty" query:"Attribute,flat,key=Name,value=Value"`
		MD5OfMessageAttributes string            `json:"MD5OfMessageAttributes,omitempty"`
		MessageAttributes      map[string]Attr   `json:"MessageAttributes,omitempty" query:"MessageAttribute,flat,key=Name,value=Value"`
	}
	receiveIn struct {
		QueueUrl                    string   `json:"QueueUrl"`
		AttributeNames              []string `json:"AttributeNames" query:"AttributeName,flat"`
		MessageSystemAttributeNames []string `json:"MessageSystemAttributeNames" query:"AttributeName,flat"`
		MessageAttributeNames       []string `json:"MessageAttributeNames" query:"MessageAttributeName,flat"`
		MaxNumberOfMessages         *int     `json:"MaxNumberOfMessages"`
		VisibilityTimeout           *int     `json:"VisibilityTimeout"`
		WaitTimeSeconds             *int     `json:"WaitTimeSeconds"`
		ReceiveRequestAttemptId     string   `json:"ReceiveRequestAttemptId"`
	}
	receiveOut struct {
		Messages []Message `json:"Messages,omitempty" query:"Message,flat"`
	}
	deleteMessageIn struct {
		QueueUrl      string `json:"QueueUrl"`
		ReceiptHandle string `json:"ReceiptHandle"`
	}
	deleteEntry struct {
		Id            string `json:"Id"`
		ReceiptHandle string `json:"ReceiptHandle"`
	}
	deleteBatchIn struct {
		QueueUrl string        `json:"QueueUrl"`
		Entries  []deleteEntry `json:"Entries" query:"DeleteMessageBatchRequestEntry,flat"`
	}
	idEntry struct {
		Id string `json:"Id"`
	}
	deleteBatchOut struct {
		Successful []idEntry    `json:"Successful" query:"DeleteMessageBatchResultEntry,flat"`
		Failed     []batchError `json:"Failed" query:"BatchResultErrorEntry,flat"`
	}
	visibilityIn struct {
		QueueUrl          string `json:"QueueUrl"`
		ReceiptHandle     string `json:"ReceiptHandle"`
		VisibilityTimeout int    `json:"VisibilityTimeout"`
	}
	visibilityEntry struct {
		Id                string `json:"Id"`
		ReceiptHandle     string `json:"ReceiptHandle"`
		VisibilityTimeout int    `json:"VisibilityTimeout"`
	}
	visibilityBatchIn struct {
		QueueUrl string            `json:"QueueUrl"`
		Entries  []visibilityEntry `json:"Entries" query:"ChangeMessageVisibilityBatchRequestEntry,flat"`
	}
	visibilityBatchOut struct {
		Successful []idEntry    `json:"Successful" query:"ChangeMessageVisibilityBatchResultEntry,flat"`
		Failed     []batchError `json:"Failed" query:"BatchResultErrorEntry,flat"`
	}
)

func (s *Service) registerMessages() {
	t := s.table
	protocol.Register(t, "SendMessage", s.sendMessage)
	protocol.Register(t, "SendMessageBatch", s.sendMessageBatch)
	protocol.Register(t, "ReceiveMessage", s.receiveMessage)
	protocol.Register(t, "DeleteMessage", s.deleteMessage)
	protocol.Register(t, "DeleteMessageBatch", s.deleteMessageBatch)
	protocol.Register(t, "ChangeMessageVisibility", s.changeMessageVisibility)
	protocol.Register(t, "ChangeMessageVisibilityBatch", s.changeMessageVisibilityBatch)
	protocol.Register(t, "PurgeQueue", s.purgeQueue)
	protocol.Register(t, "StartMessageMoveTask", s.startMessageMoveTask)
	protocol.Register(t, "ListMessageMoveTasks", s.listMessageMoveTasks)
	protocol.Register(t, "CancelMessageMoveTask", s.cancelMessageMoveTask)
}

// row is a stored message. Times are milliseconds since the epoch.
type row struct {
	seq                                      int64
	id, body, md5, md5Attrs, trace, sender   string
	attrs                                    map[string]Attr
	sent, visibleAt, firstReceived           int64
	receiveCount                             int
	handle, group, dedup, fifoSeq, dlqSource string
}

const rowCols = `seq, id, body, md5, attrs, md5_attrs, trace, sender, sent, visible_at, first_received, receive_count, handle, group_id, dedup_id, fifo_seq, dlq_source`

func scanRows(rows *sql.Rows) ([]*row, error) {
	defer rows.Close()
	var out []*row
	for rows.Next() {
		m := &row{}
		var attrs string
		if err := rows.Scan(&m.seq, &m.id, &m.body, &m.md5, &attrs, &m.md5Attrs, &m.trace, &m.sender, &m.sent, &m.visibleAt,
			&m.firstReceived, &m.receiveCount, &m.handle, &m.group, &m.dedup, &m.fifoSeq, &m.dlqSource); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(attrs), &m.attrs); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func insertRow(ctx context.Context, tx *sql.Tx, region, queue string, m *row) error {
	attrs, _ := json.Marshal(m.attrs)
	_, err := tx.ExecContext(ctx, `INSERT INTO sqs_messages (id, region, queue, body, md5, attrs, md5_attrs, trace, sender, sent, visible_at,
		first_received, receive_count, handle, group_id, dedup_id, fifo_seq, dlq_source) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.id, region, queue, m.body, m.md5, string(attrs), m.md5Attrs, m.trace, m.sender, m.sent, m.visibleAt,
		m.firstReceived, m.receiveCount, m.handle, m.group, m.dedup, m.fifoSeq, m.dlqSource)
	return err
}

// sweep deletes the queue's expired messages and moves the ones that used up
// their receives to the dead-letter queue.
func (s *Service) sweep(ctx context.Context, tx *sql.Tx, q *queue, now int64) error {
	ref := q.ref
	retention := int64(q.intAttr("MessageRetentionPeriod")) * 1000
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqs_messages WHERE region = ? AND queue = ? AND sent <= ?`, ref.region, ref.name, now-retention); err != nil {
		return err
	}
	for _, table := range []string{"sqs_dedup", "sqs_attempts"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE expires <= ?`, now); err != nil {
			return err
		}
	}
	target, maxReceives, err := ParseRedrivePolicy(q.attrs["RedrivePolicy"])
	if err != nil {
		return nil
	}
	dlq, err := refFromARN(target)
	if err != nil || dlq.account != ref.account {
		return nil
	}
	dq, err := loadQueue(ctx, tx, dlq)
	if err != nil {
		return nil // the target is gone: messages stay where they are
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+` FROM sqs_messages WHERE region = ? AND queue = ? AND visible_at <= ? AND receive_count >= ? ORDER BY seq`,
		ref.region, ref.name, now, maxReceives)
	if err != nil {
		return err
	}
	moving, err := scanRows(rows)
	if err != nil {
		return err
	}
	for _, m := range moving {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqs_messages WHERE id = ?`, m.id); err != nil {
			return err
		}
		m.receiveCount, m.firstReceived, m.handle, m.visibleAt, m.dlqSource = 0, 0, "", now, ref.arn()
		if dq.fifo() {
			dq.seq++
			m.fifoSeq = fifoSeqNumber(dq.seq)
		}
		if err := insertRow(ctx, tx, dlq.region, dlq.name, m); err != nil {
			return err
		}
	}
	if len(moving) > 0 && dq.fifo() {
		return dq.save(ctx, tx)
	}
	return nil
}

type sendReq struct {
	body, group, dedup, sender string
	delay                      *int
	attrs, sys                 map[string]Attr
}

type sendRes struct {
	id, md5Body, md5Attrs, md5Sys, fifoSeq string
	deduplicated                           bool
}

// sendTo puts a message in q, inside tx.
func (s *Service) sendTo(ctx context.Context, tx *sql.Tx, q *queue, r sendReq, now int64) (sendRes, error) {
	if r.body == "" {
		return sendRes{}, errMissing("MessageBody")
	}
	if max := q.intAttr("MaximumMessageSize"); len(r.body) > max {
		return sendRes{}, errInvalidParam("One or more parameters are invalid. Reason: Message must be shorter than %d bytes.", max)
	}
	if !validBody(r.body) {
		return sendRes{}, qerr("InvalidMessageContents", "", "Invalid characters found. Valid unicode characters are #x9 | #xA | #xD | #x20 to #xD7FF | #xE000 to #xFFFD | #x10000 to #x10FFFF")
	}
	if err := validateMessageAttrs(r.attrs); err != nil {
		return sendRes{}, err
	}
	trace := ""
	for name, a := range r.sys {
		if name != "AWSTraceHeader" || a.DataType != "String" || a.StringValue == "" {
			return sendRes{}, errInvalidParam("Message system attribute %q isn't supported: only AWSTraceHeader of type String is.", name)
		}
		trace = a.StringValue
	}
	delaySeconds := q.intAttr("DelaySeconds")
	if r.delay != nil {
		if *r.delay < 0 || *r.delay > 900 {
			return sendRes{}, errInvalidParam("Value %d for parameter DelaySeconds is invalid. Reason: DelaySeconds must be >= 0 and <= 900.", *r.delay)
		}
		if q.fifo() && *r.delay != 0 {
			return sendRes{}, errInvalidParam("Value %d for parameter DelaySeconds is invalid. Reason: The request include parameter that is not valid for this queue type.", *r.delay)
		}
		delaySeconds = *r.delay
	}

	m := &row{
		id: uuid.NewString(), body: r.body, md5: hexMD5([]byte(r.body)), attrs: r.attrs, md5Attrs: MD5OfAttributes(r.attrs),
		trace: trace, sender: r.sender, sent: now, visibleAt: now + int64(delaySeconds)*1000, group: r.group,
	}
	if m.attrs == nil {
		m.attrs = map[string]Attr{}
	}
	res := sendRes{id: m.id, md5Body: m.md5, md5Attrs: m.md5Attrs}
	if trace != "" {
		res.md5Sys = MD5OfAttributes(map[string]Attr{"AWSTraceHeader": {DataType: "String", StringValue: trace}})
	}

	var key string
	if q.fifo() {
		if r.group == "" {
			return sendRes{}, errMissing("MessageGroupId")
		}
		eff := q.eff()
		id, ok := dedupID(r.dedup, r.body, eff["ContentBasedDeduplication"] == "true")
		if !ok {
			return sendRes{}, errInvalidParam("The queue should either have ContentBasedDeduplication enabled or MessageDeduplicationId provided explicitly")
		}
		m.dedup = id
		key = dedupKey(eff["DeduplicationScope"], r.group, id)
		var prevID, prevSeq string
		err := tx.QueryRowContext(ctx, `SELECT message_id, fifo_seq FROM sqs_dedup WHERE region = ? AND queue = ? AND key = ? AND expires > ?`,
			q.ref.region, q.ref.name, key, now).Scan(&prevID, &prevSeq)
		if err == nil {
			res.id, res.fifoSeq, res.deduplicated = prevID, prevSeq, true
			return res, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return sendRes{}, err
		}
		q.seq++
		m.fifoSeq = fifoSeqNumber(q.seq)
		res.fifoSeq = m.fifoSeq
		if err := q.save(ctx, tx); err != nil {
			return sendRes{}, err
		}
	} else if r.dedup != "" {
		return sendRes{}, errInvalidParam("The request include parameter that is not valid for this queue type. MessageDeduplicationId is for FIFO queues.")
	}
	if err := insertRow(ctx, tx, q.ref.region, q.ref.name, m); err != nil {
		return sendRes{}, err
	}
	if key != "" {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sqs_dedup (region, queue, key, message_id, fifo_seq, expires) VALUES (?, ?, ?, ?, ?, ?)`,
			q.ref.region, q.ref.name, key, m.id, m.fifoSeq, now+dedupWindowMs); err != nil {
			return sendRes{}, err
		}
	}
	return res, nil
}

func (s *Service) sendMessage(ctx context.Context, in *sendIn) (*sendOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	var res sendRes
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		var err error
		res, err = s.sendTo(ctx, tx, q, sendReq{
			body: in.MessageBody, group: in.MessageGroupId, dedup: in.MessageDeduplicationId, sender: protocol.CallerFrom(ctx).UserID,
			delay: in.DelaySeconds, attrs: in.MessageAttributes, sys: in.MessageSystemAttributes,
		}, s.nowMs())
		return err
	})
	if err != nil {
		return nil, err
	}
	s.wake.notify()
	if !res.deduplicated {
		s.emitCount(ctx, ref, "NumberOfMessagesSent", 1)
	}
	return &sendOut{MD5OfMessageBody: res.md5Body, MD5OfMessageAttributes: res.md5Attrs, MD5OfMessageSystemAttributes: res.md5Sys, MessageId: res.id, SequenceNumber: res.fifoSeq}, nil
}

// validateBatch checks what every batch operation requires of its entry ids.
func validateBatch(op string, ids []string) error {
	if len(ids) == 0 {
		return qerr("EmptyBatchRequest", "AWS.SimpleQueueService.EmptyBatchRequest", "There should be at least one %sRequestEntry in the request.", op)
	}
	if len(ids) > 10 {
		return qerr("TooManyEntriesInBatchRequest", "AWS.SimpleQueueService.TooManyEntriesInBatchRequest", "The batch request contains %d entries, which is more than the allowed maximum of 10.", len(ids))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !batchID.MatchString(id) {
			return qerr("InvalidBatchEntryId", "AWS.SimpleQueueService.InvalidBatchEntryId", "A batch entry id can only contain alphanumeric characters, hyphens and underscores. It can be at most 80 letters long.")
		}
		if seen[id] {
			return qerr("BatchEntryIdsNotDistinct", "AWS.SimpleQueueService.BatchEntryIdsNotDistinct", "Id %s repeated.", id)
		}
		seen[id] = true
	}
	return nil
}

func failure(id string, err error) batchError {
	e := protocol.AsError(err)
	code := e.Code
	if e.QueryCode != "" {
		code = e.QueryCode
	}
	return batchError{Id: id, SenderFault: e.Fault() == "Sender", Code: code, Message: e.Message}
}

func (s *Service) sendMessageBatch(ctx context.Context, in *sendBatchIn) (*sendBatchOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(in.Entries))
	total := 0
	for i, e := range in.Entries {
		ids[i] = e.Id
		total += len(e.MessageBody)
	}
	if err := validateBatch("SendMessageBatch", ids); err != nil {
		return nil, err
	}
	if total > 1048576 {
		return nil, qerr("BatchRequestTooLong", "AWS.SimpleQueueService.BatchRequestTooLong", "Batch requests cannot be longer than 1048576 bytes. You have sent %d bytes.", total)
	}
	out := &sendBatchOut{}
	sent := 0
	sender := protocol.CallerFrom(ctx).UserID
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		now := s.nowMs()
		for _, e := range in.Entries {
			// Each entry is its own savepoint so a rejected one leaves nothing behind.
			if _, err := tx.ExecContext(ctx, `SAVEPOINT entry`); err != nil {
				return err
			}
			seq := q.seq
			res, err := s.sendTo(ctx, tx, q, sendReq{
				body: e.MessageBody, group: e.MessageGroupId, dedup: e.MessageDeduplicationId, sender: sender,
				delay: e.DelaySeconds, attrs: e.MessageAttributes, sys: e.MessageSystemAttributes,
			}, now)
			if err != nil {
				q.seq = seq
				if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO entry`); rerr != nil {
					return rerr
				}
				tx.ExecContext(ctx, `RELEASE entry`)
				var pe *protocol.Error
				if !errors.As(err, &pe) {
					return err
				}
				out.Failed = append(out.Failed, failure(e.Id, err))
				continue
			}
			if _, err := tx.ExecContext(ctx, `RELEASE entry`); err != nil {
				return err
			}
			if !res.deduplicated {
				sent++
			}
			out.Successful = append(out.Successful, sendResultEntry{Id: e.Id, MessageId: res.id, MD5OfMessageBody: res.md5Body,
				MD5OfMessageAttributes: res.md5Attrs, MD5OfMessageSystemAttributes: res.md5Sys, SequenceNumber: res.fifoSeq})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.wake.notify()
	s.emitCount(ctx, ref, "NumberOfMessagesSent", sent)
	return out, nil
}

type recvReq struct {
	max        int
	visibility *int
	attemptID  string
}

// receive hands out up to r.max messages of a queue and makes them invisible.
func (s *Service) receive(ctx context.Context, ref queueRef, r recvReq) ([]*row, *queue, error) {
	if r.max < 1 || r.max > 10 {
		return nil, nil, errInvalidParam("Value %d for parameter MaxNumberOfMessages is invalid. Reason: Must be between 1 and 10, if provided.", r.max)
	}
	if r.visibility != nil && (*r.visibility < 0 || *r.visibility > 43200) {
		return nil, nil, errInvalidParam("Value %d for parameter VisibilityTimeout is invalid. Reason: Must be between 0 and 43200, if provided.", *r.visibility)
	}
	var got []*row
	var q *queue
	err := s.inQueue(ctx, ref, func(tx *sql.Tx, loaded *queue) error {
		q = loaded
		now := s.nowMs()
		if err := s.sweep(ctx, tx, q, now); err != nil {
			return err
		}
		if q.fifo() && r.attemptID != "" {
			var ids string
			err := tx.QueryRowContext(ctx, `SELECT ids FROM sqs_attempts WHERE region = ? AND queue = ? AND attempt = ?`, ref.region, ref.name, r.attemptID).Scan(&ids)
			if err == nil {
				// A retry of an earlier call gets the same messages back.
				for _, id := range strings.Fields(ids) {
					rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+` FROM sqs_messages WHERE id = ?`, id)
					if err != nil {
						return err
					}
					found, err := scanRows(rows)
					if err != nil {
						return err
					}
					got = append(got, found...)
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var cands []*row
		if q.fifo() {
			rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+` FROM sqs_messages WHERE region = ? AND queue = ? ORDER BY seq`, ref.region, ref.name)
			if err != nil {
				return err
			}
			all, err := scanRows(rows)
			if err != nil {
				return err
			}
			fr := make([]fifoRow, len(all))
			for i, m := range all {
				fr[i] = fifoRow{Group: m.group, Visible: m.visibleAt <= now, InFlight: m.receiveCount > 0 && m.visibleAt > now}
			}
			for _, i := range fifoPick(fr, r.max) {
				cands = append(cands, all[i])
			}
		} else {
			rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+` FROM sqs_messages WHERE region = ? AND queue = ? AND visible_at <= ? ORDER BY seq LIMIT ?`,
				ref.region, ref.name, now, r.max)
			if err != nil {
				return err
			}
			if cands, err = scanRows(rows); err != nil {
				return err
			}
		}
		timeout := q.intAttr("VisibilityTimeout")
		if r.visibility != nil {
			timeout = *r.visibility
		}
		for _, m := range cands {
			m.receiveCount++
			if m.firstReceived == 0 {
				m.firstReceived = now
			}
			m.visibleAt = now + int64(timeout)*1000
			m.handle = newHandle(m.id, uuid.NewString())
			if _, err := tx.ExecContext(ctx, `UPDATE sqs_messages SET receive_count = ?, first_received = ?, visible_at = ?, handle = ? WHERE id = ?`,
				m.receiveCount, m.firstReceived, m.visibleAt, m.handle, m.id); err != nil {
				return err
			}
		}
		got = cands
		if q.fifo() && r.attemptID != "" && len(got) > 0 {
			ids := make([]string, len(got))
			for i, m := range got {
				ids[i] = m.id
			}
			_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sqs_attempts (region, queue, attempt, expires, ids) VALUES (?, ?, ?, ?, ?)`,
				ref.region, ref.name, r.attemptID, now+dedupWindowMs, strings.Join(ids, " "))
			return err
		}
		return nil
	})
	return got, q, err
}

// receiveWait is receive with long polling: it waits, in real time, up to
// wait for a message, waking when one is sent. The queue's visibility and
// delays still run on the injected clock, so it looks again every second.
func (s *Service) receiveWait(ctx context.Context, ref queueRef, r recvReq, wait time.Duration) ([]*row, *queue, error) {
	deadline := time.Now().Add(wait)
	for {
		woken := s.wake.wait()
		rows, q, err := s.receive(ctx, ref, r)
		if err != nil || len(rows) > 0 || wait <= 0 {
			return rows, q, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return rows, q, nil
		}
		timer := time.NewTimer(min(remaining, time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return rows, q, nil
		case <-woken:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// systemAttrs are the attributes ReceiveMessage can report for a message.
func systemAttrs(q *queue, m *row, names []string) map[string]string {
	if len(names) == 0 {
		return nil
	}
	all := map[string]string{
		"SenderId":                         m.sender,
		"SentTimestamp":                    strconv.FormatInt(m.sent, 10),
		"ApproximateReceiveCount":          strconv.Itoa(m.receiveCount),
		"ApproximateFirstReceiveTimestamp": strconv.FormatInt(m.firstReceived, 10),
	}
	if q.fifo() {
		all["SequenceNumber"] = m.fifoSeq
		all["MessageDeduplicationId"] = m.dedup
		all["MessageGroupId"] = m.group
	}
	if m.trace != "" {
		all["AWSTraceHeader"] = m.trace
	}
	if m.dlqSource != "" {
		all["DeadLetterQueueSourceArn"] = m.dlqSource
	}
	out := map[string]string{}
	for k, v := range all {
		if matchesName(names, k) {
			out[k] = v
		}
	}
	return out
}

func toMessage(q *queue, m *row, sysNames, attrNames []string) Message {
	out := Message{MessageId: m.id, ReceiptHandle: m.handle, MD5OfBody: m.md5, Body: m.body, Attributes: systemAttrs(q, m, sysNames)}
	for name, a := range m.attrs {
		if matchesName(attrNames, name) {
			if out.MessageAttributes == nil {
				out.MessageAttributes = map[string]Attr{}
			}
			out.MessageAttributes[name] = a
		}
	}
	out.MD5OfMessageAttributes = MD5OfAttributes(out.MessageAttributes)
	return out
}

func (s *Service) receiveMessage(ctx context.Context, in *receiveIn) (*receiveOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	wait := time.Duration(0)
	if in.WaitTimeSeconds != nil {
		if *in.WaitTimeSeconds < 0 || *in.WaitTimeSeconds > 20 {
			return nil, errInvalidParam("Value %d for parameter WaitTimeSeconds is invalid. Reason: Must be >= 0 and <= 20, if provided.", *in.WaitTimeSeconds)
		}
		wait = time.Duration(*in.WaitTimeSeconds) * time.Second
	} else {
		// The queue's own default applies when the call doesn't say.
		var q *queue
		if err := s.inQueue(ctx, ref, func(_ *sql.Tx, loaded *queue) error { q = loaded; return nil }); err != nil {
			return nil, err
		}
		wait = time.Duration(q.intAttr("ReceiveMessageWaitTimeSeconds")) * time.Second
	}
	rows, q, err := s.receiveWait(ctx, ref, recvReq{max: intOr(in.MaxNumberOfMessages, 1), visibility: in.VisibilityTimeout, attemptID: in.ReceiveRequestAttemptId}, wait)
	if err != nil {
		return nil, err
	}
	s.emitReceive(ctx, ref, len(rows))
	sysNames := append(append([]string{}, in.AttributeNames...), in.MessageSystemAttributeNames...)
	out := &receiveOut{}
	for _, m := range rows {
		out.Messages = append(out.Messages, toMessage(q, m, sysNames, in.MessageAttributeNames))
	}
	return out, nil
}

func (s *Service) deleteHandles(ctx context.Context, tx *sql.Tx, ref queueRef, handles ...string) error {
	for _, h := range handles {
		id, ok := decodeHandle(h)
		if !ok {
			return qerr("ReceiptHandleIsInvalid", "ReceiptHandleIsInvalid", "The input receipt handle %q is not a valid receipt handle.", h)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqs_messages WHERE id = ? AND region = ? AND queue = ?`, id, ref.region, ref.name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) deleteMessage(ctx context.Context, in *deleteMessageIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if in.ReceiptHandle == "" {
		return nil, errMissing("ReceiptHandle")
	}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error { return s.deleteHandles(ctx, tx, ref, in.ReceiptHandle) })
	if err == nil {
		s.emitCount(ctx, ref, "NumberOfMessagesDeleted", 1)
	}
	return nil, err
}

// batchResults runs one step per entry, collecting a protocol error as that
// entry's failure and anything else as the call's.
func batchResults(ids []string, step func(i int) error) (ok []idEntry, failed []batchError, err error) {
	for i, id := range ids {
		if err := step(i); err != nil {
			var pe *protocol.Error
			if !errors.As(err, &pe) {
				return nil, nil, err
			}
			failed = append(failed, failure(id, err))
			continue
		}
		ok = append(ok, idEntry{id})
	}
	return ok, failed, nil
}

func (s *Service) deleteMessageBatch(ctx context.Context, in *deleteBatchIn) (*deleteBatchOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(in.Entries))
	for i, e := range in.Entries {
		ids[i] = e.Id
	}
	if err := validateBatch("DeleteMessageBatch", ids); err != nil {
		return nil, err
	}
	out := &deleteBatchOut{}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		var err error
		out.Successful, out.Failed, err = batchResults(ids, func(i int) error { return s.deleteHandles(ctx, tx, ref, in.Entries[i].ReceiptHandle) })
		return err
	})
	if err == nil {
		s.emitCount(ctx, ref, "NumberOfMessagesDeleted", len(out.Successful))
	}
	return out, err
}

func (s *Service) setVisibility(ctx context.Context, tx *sql.Tx, ref queueRef, handle string, timeout int) error {
	id, ok := decodeHandle(handle)
	if !ok {
		return qerr("ReceiptHandleIsInvalid", "ReceiptHandleIsInvalid", "The input receipt handle %q is not a valid receipt handle.", handle)
	}
	if timeout < 0 || timeout > 43200 {
		return errInvalidParam("Value %d for parameter VisibilityTimeout is invalid. Reason: Must be between 0 and 43200, if provided.", timeout)
	}
	now := s.nowMs()
	res, err := tx.ExecContext(ctx, `UPDATE sqs_messages SET visible_at = ? WHERE id = ? AND region = ? AND queue = ? AND receive_count > 0 AND visible_at > ?`,
		now+int64(timeout)*1000, id, ref.region, ref.name, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return qerr("MessageNotInflight", "AWS.SimpleQueueService.MessageNotInflight", "Message is not in flight.")
	}
	return nil
}

func (s *Service) changeMessageVisibility(ctx context.Context, in *visibilityIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if in.ReceiptHandle == "" {
		return nil, errMissing("ReceiptHandle")
	}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		return s.setVisibility(ctx, tx, ref, in.ReceiptHandle, in.VisibilityTimeout)
	})
	if err == nil && in.VisibilityTimeout == 0 {
		s.wake.notify()
	}
	return nil, err
}

func (s *Service) changeMessageVisibilityBatch(ctx context.Context, in *visibilityBatchIn) (*visibilityBatchOut, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(in.Entries))
	for i, e := range in.Entries {
		ids[i] = e.Id
	}
	if err := validateBatch("ChangeMessageVisibilityBatch", ids); err != nil {
		return nil, err
	}
	out := &visibilityBatchOut{}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		var err error
		out.Successful, out.Failed, err = batchResults(ids, func(i int) error {
			e := in.Entries[i]
			return s.setVisibility(ctx, tx, ref, e.ReceiptHandle, e.VisibilityTimeout)
		})
		return err
	})
	s.wake.notify()
	return out, err
}

func (s *Service) purgeQueue(ctx context.Context, in *queueIn) (*struct{}, error) {
	ref, err := refFromURL(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	return nil, s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		now := s.nowMs()
		result, err := tx.ExecContext(ctx, `UPDATE sqs_queues SET last_purge = ?
			WHERE region = ? AND name = ? AND (last_purge IS NULL OR last_purge <= ?)`,
			now, ref.region, ref.name, now-time.Minute.Milliseconds())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return qerr("PurgeQueueInProgress", "AWS.SimpleQueueService.PurgeQueueInProgress",
				"Only one PurgeQueue operation on %s is allowed every 60 seconds.", ref.name)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sqs_messages WHERE region = ? AND queue = ?`, ref.region, ref.name)
		return err
	})
}

// QueueMessage is a message handed to another service by ReceiveBatch.
type QueueMessage struct {
	MessageID     string
	ReceiptHandle string
	Body          string
	MD5OfBody     string
	// Attributes are the system attributes SQS reports (SentTimestamp,
	// ApproximateReceiveCount, SenderId, and for FIFO queues MessageGroupId
	// and SequenceNumber).
	Attributes        map[string]string
	MessageAttributes map[string]Attr
}

// ReceiveBatch takes up to max messages from the queue named by queueARN, for
// a service that consumes a queue itself (Lambda event source mappings). They
// become invisible for visibility, or for the queue's VisibilityTimeout when
// it's zero, and come back unless DeleteBatch removes them. It never waits.
func (s *Service) ReceiveBatch(ctx context.Context, queueARN string, max int, visibility time.Duration) ([]QueueMessage, error) {
	ref, err := refFromARN(queueARN)
	if err != nil {
		return nil, err
	}
	r := recvReq{max: max}
	if visibility > 0 {
		secs := int(visibility.Round(time.Second) / time.Second)
		r.visibility = &secs
	}
	rows, q, err := s.receive(ctx, ref, r)
	if err != nil {
		return nil, err
	}
	s.emitReceive(ctx, ref, len(rows))
	var out []QueueMessage
	for _, m := range rows {
		msg := toMessage(q, m, []string{"All"}, []string{"All"})
		out = append(out, QueueMessage{MessageID: msg.MessageId, ReceiptHandle: msg.ReceiptHandle, Body: msg.Body, MD5OfBody: msg.MD5OfBody,
			Attributes: msg.Attributes, MessageAttributes: msg.MessageAttributes})
	}
	return out, nil
}

// DeleteBatch deletes messages ReceiveBatch returned, by receipt handle.
func (s *Service) DeleteBatch(ctx context.Context, queueARN string, receiptHandles []string) error {
	ref, err := refFromARN(queueARN)
	if err != nil {
		return err
	}
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error { return s.deleteHandles(ctx, tx, ref, receiptHandles...) })
	if err == nil {
		s.emitCount(ctx, ref, "NumberOfMessagesDeleted", len(receiptHandles))
	}
	return err
}

// Receive delivers a message from another service to the queue ARN names
// (SNS, EventBridge, S3 notifications). Its Attributes become String message
// attributes; for a FIFO queue, GroupID and DeduplicationID are used, with a
// default group and a fresh deduplication id when the sender gave none.
func (s *Service) Receive(ctx context.Context, arn string, m awslocal.Message) error {
	ref, err := refFromARN(arn)
	if err != nil {
		return err
	}
	req := sendReq{body: string(m.Body), sender: m.Source}
	for k, v := range m.Attributes {
		if v == "" {
			continue
		}
		if req.attrs == nil {
			req.attrs = map[string]Attr{}
		}
		req.attrs[k] = Attr{DataType: "String", StringValue: v}
	}
	var res sendRes
	err = s.inQueue(ctx, ref, func(tx *sql.Tx, q *queue) error {
		if q.fifo() {
			req.group, req.dedup = m.GroupID, m.DeduplicationID
			if req.group == "" {
				req.group = "default"
			}
			if req.dedup == "" && q.eff()["ContentBasedDeduplication"] != "true" {
				req.dedup = uuid.NewString()
			}
		}
		var err error
		res, err = s.sendTo(ctx, tx, q, req, s.nowMs())
		return err
	})
	if err != nil {
		return fmt.Errorf("deliver to %s: %w", arn, err)
	}
	s.wake.notify()
	if !res.deduplicated {
		s.emitCount(ctx, ref, "NumberOfMessagesSent", 1)
	}
	return nil
}

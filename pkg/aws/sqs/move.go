package sqs

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const maxMoveRate = 500

type startMoveIn struct {
	SourceArn                    string
	DestinationArn               string
	MaxNumberOfMessagesPerSecond *int
}

type moveHandle struct {
	TaskHandle string
}

type listMovesIn struct {
	SourceArn  string
	MaxResults *int
}

type moveProgress struct {
	ApproximateNumberOfMessagesMoved int64
}

type moveTask struct {
	moveProgress
	ApproximateNumberOfMessagesToMove int64
	SourceArn                         string
	DestinationArn                    string `json:"DestinationArn,omitempty"`
	FailureReason                     string `json:"FailureReason,omitempty"`
	MaxNumberOfMessagesPerSecond      *int   `json:"MaxNumberOfMessagesPerSecond,omitempty"`
	StartedTimestamp                  int64
	Status                            string
	TaskHandle                        string `json:"TaskHandle,omitempty"`
}

type listMovesOut struct {
	Results []moveTask `query:"Result,flat"`
}

func moveQueueRef(raw, field string) (queueRef, error) {
	if raw == "" {
		return queueRef{}, errMissing(field)
	}
	ref, err := refFromARN(raw)
	if err != nil || !awslocal.ValidAccount(ref.account) || ref.region == "" || strings.Contains(ref.name, ":") {
		return queueRef{}, errInvalidParam("Value %s for parameter %s is invalid. Reason: Invalid ARN.", raw, field)
	}
	return ref, nil
}

func moveResourceMissing() error {
	return qerr("ResourceNotFoundException", "", "One or more specified resources don't exist.")
}

func loadMoveQueue(ctx context.Context, tx *sql.Tx, ref queueRef) (*queue, error) {
	q, err := loadQueue(ctx, tx, ref)
	var apiErr *protocol.Error
	if errors.As(err, &apiErr) && apiErr.Code == "QueueDoesNotExist" {
		return nil, moveResourceMissing()
	}
	return q, err
}

func (s *Service) startMessageMoveTask(ctx context.Context, in *startMoveIn) (*moveHandle, error) {
	src, err := moveQueueRef(in.SourceArn, "SourceArn")
	if err != nil {
		return nil, err
	}
	rate := in.MaxNumberOfMessagesPerSecond
	if rate != nil && (*rate < 1 || *rate > maxMoveRate) {
		return nil, errInvalidParam("Value %d for parameter MaxNumberOfMessagesPerSecond is invalid. Reason: Must be between 1 and 500.", *rate)
	}
	var dest queueRef
	if in.DestinationArn != "" {
		dest, err = moveQueueRef(in.DestinationArn, "DestinationArn")
		if err != nil {
			return nil, err
		}
		if dest == src || dest.account != src.account || dest.region != src.region {
			return nil, errInvalidParam("Value %s for parameter DestinationArn is invalid.", in.DestinationArn)
		}
	}
	out := &moveHandle{TaskHandle: uuid.NewString()}
	err = s.inTx(ctx, src.account, func(tx *sql.Tx) error {
		q, err := loadMoveQueue(ctx, tx, src)
		if err != nil {
			return err
		}
		sources, err := deadLetterSources(ctx, tx, src)
		if err != nil {
			return err
		}
		if len(sources) == 0 {
			return errInvalidParam("Value %s for parameter SourceArn is invalid. Reason: The specified queue is not a dead-letter queue.", in.SourceArn)
		}
		if in.DestinationArn != "" {
			dq, err := loadMoveQueue(ctx, tx, dest)
			if err != nil {
				return err
			}
			if q.fifo() != dq.fifo() {
				return errInvalidParam("Value %s for parameter DestinationArn is invalid. Reason: The source and destination queues must be the same type.", in.DestinationArn)
			}
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqs_move_tasks
			WHERE region = ? AND queue = ? AND status IN ('RUNNING', 'CANCELLING'))`, src.region, src.name).Scan(&active); err != nil {
			return err
		}
		if active {
			return qerr("UnsupportedOperation", "AWS.SimpleQueueService.UnsupportedOperation", "Only one active message movement task is supported per queue at any given time.")
		}
		now := s.nowMs()
		if err := s.sweep(ctx, tx, q, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sqs_move_tasks (handle, region, queue, destination, rate, started, last_tick, status, initial_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'RUNNING', (SELECT COUNT(*) FROM sqs_messages WHERE region = ? AND queue = ?))`,
			out.TaskHandle, src.region, src.name, in.DestinationArn, rate, now, now, src.region, src.name)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sqs_move_tasks WHERE region = ? AND queue = ? AND id IN (
			SELECT id FROM sqs_move_tasks WHERE region = ? AND queue = ? ORDER BY id DESC LIMIT -1 OFFSET 10)`,
			src.region, src.name, src.region, src.name)
		return err
	})
	return out, err
}

func (s *Service) listMessageMoveTasks(ctx context.Context, in *listMovesIn) (*listMovesOut, error) {
	src, err := moveQueueRef(in.SourceArn, "SourceArn")
	if err != nil {
		return nil, err
	}
	limit := 1
	if in.MaxResults != nil {
		limit = *in.MaxResults
		if limit < 1 || limit > 10 {
			return nil, errInvalidParam("Value %d for parameter MaxResults is invalid. Reason: Must be between 1 and 10.", limit)
		}
	}
	out := &listMovesOut{Results: []moveTask{}}
	err = s.inTx(ctx, src.account, func(tx *sql.Tx) error {
		if _, err := loadMoveQueue(ctx, tx, src); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT handle, destination, rate, started, status, moved,
			CASE WHEN status = 'COMPLETED' THEN 0 ELSE initial_count END, failure
			FROM sqs_move_tasks WHERE region = ? AND queue = ? ORDER BY id DESC LIMIT ?`, src.region, src.name, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			task := moveTask{SourceArn: src.arn()}
			if err := rows.Scan(&task.TaskHandle, &task.DestinationArn, &task.MaxNumberOfMessagesPerSecond,
				&task.StartedTimestamp, &task.Status, &task.ApproximateNumberOfMessagesMoved,
				&task.ApproximateNumberOfMessagesToMove, &task.FailureReason); err != nil {
				return err
			}
			if task.Status != "RUNNING" {
				task.TaskHandle = ""
			}
			out.Results = append(out.Results, task)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Service) cancelMessageMoveTask(ctx context.Context, in *moveHandle) (*moveProgress, error) {
	if in.TaskHandle == "" {
		return nil, errMissing("TaskHandle")
	}
	caller := protocol.CallerFrom(ctx)
	out := &moveProgress{}
	err := s.inTx(ctx, caller.Account, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `UPDATE sqs_move_tasks SET status = 'CANCELLING'
			WHERE region = ? AND handle = ? AND status = 'RUNNING' RETURNING moved`, caller.Region, in.TaskHandle).
			Scan(&out.ApproximateNumberOfMessagesMoved)
		if errors.Is(err, sql.ErrNoRows) {
			return moveResourceMissing()
		}
		return err
	})
	return out, err
}

// moveBudget carries fractional seconds forward without banking unused message slots.
func moveBudget(last, now int64, rate int, remaining int64) (limit, next int64) {
	seconds := max(0, (now-last)/1000)
	return min(remaining, seconds*int64(rate)), last + seconds*1000
}

func (s *Service) tickMoveTasks(ctx context.Context, account string, db *sql.DB) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM sqs_move_tasks WHERE status IN ('RUNNING', 'CANCELLING') ORDER BY id`)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		var moved int64
		err := s.inTx(ctx, account, func(tx *sql.Tx) error {
			var err error
			moved, err = s.tickMoveTask(ctx, tx, account, id, s.nowMs())
			return err
		})
		if err == nil && moved > 0 {
			s.wake.notify()
		}
	}
}

func (s *Service) tickMoveTask(ctx context.Context, tx *sql.Tx, account string, id, now int64) (int64, error) {
	src := queueRef{account: account}
	var status, destination string
	var rate int
	var last int64
	err := tx.QueryRowContext(ctx, `SELECT region, queue, status, destination, COALESCE(rate, ?), last_tick
		FROM sqs_move_tasks WHERE id = ? AND status IN ('RUNNING', 'CANCELLING')`, maxMoveRate, id).
		Scan(&src.region, &src.name, &status, &destination, &rate, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if status == "CANCELLING" {
		_, err := tx.ExecContext(ctx, `UPDATE sqs_move_tasks SET status = 'CANCELLED' WHERE id = ?`, id)
		return 0, err
	}

	var remaining int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqs_messages WHERE region = ? AND queue = ?`, src.region, src.name).
		Scan(&remaining); err != nil {
		return 0, err
	}
	limit, next := moveBudget(last, now, rate, remaining)
	rows, err := tx.QueryContext(ctx, `SELECT `+rowCols+` FROM sqs_messages
		WHERE region = ? AND queue = ? AND visible_at <= ? ORDER BY seq LIMIT ?`, src.region, src.name, now, limit)
	if err != nil {
		return 0, err
	}
	messages, err := scanRows(rows)
	if err != nil {
		return 0, err
	}

	var moved int64
	var failure string
	for _, m := range messages {
		target := destination
		if target == "" {
			target = m.dlqSource
		}
		dest, err := refFromARN(target)
		if err != nil || dest.account != account || dest == src {
			failure = "Could not determine the original source queue for a message."
			break
		}
		q, err := loadMoveQueue(ctx, tx, dest)
		var apiErr *protocol.Error
		if errors.As(err, &apiErr) && apiErr.Code == "ResourceNotFoundException" {
			failure = "The destination queue does not exist."
			break
		}
		if err != nil {
			return 0, err
		}
		if err := moveMessage(ctx, tx, q, m, now); err != nil {
			return 0, err
		}
		moved++
	}
	remaining -= moved
	switch {
	case failure != "":
		status = "FAILED"
	case remaining == 0:
		status = "COMPLETED"
	}
	_, err = tx.ExecContext(ctx, `UPDATE sqs_move_tasks SET last_tick = ?, status = ?, moved = moved + ?, failure = ?
		WHERE id = ?`, next, status, moved, failure, id)
	return moved, err
}

func moveMessage(ctx context.Context, tx *sql.Tx, dest *queue, m *row, now int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqs_messages WHERE id = ?`, m.id); err != nil {
		return err
	}
	// Redrive enqueues a fresh message so its retention and receive history start over.
	m.id, m.sent, m.visibleAt = uuid.NewString(), now, now
	m.firstReceived, m.receiveCount, m.handle, m.dlqSource = 0, 0, "", ""
	if dest.fifo() {
		dest.seq++
		m.fifoSeq = fifoSeqNumber(dest.seq)
		if err := dest.save(ctx, tx); err != nil {
			return err
		}
	}
	return insertRow(ctx, tx, dest.ref.region, dest.ref.name, m)
}

package sqs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// dedupWindowMs is how long a FIFO queue remembers deduplication ids.
const dedupWindowMs = 5 * 60 * 1000

// dedupID is the id a FIFO send is deduplicated by: the one given, or with
// content-based deduplication the SHA-256 of the body. ok is false when
// neither applies.
func dedupID(explicit, body string, contentBased bool) (id string, ok bool) {
	if explicit != "" {
		return explicit, true
	}
	if !contentBased {
		return "", false
	}
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:]), true
}

// dedupKey is what the window is keyed by: the id alone with queue scope,
// the group and id with messageGroup scope.
func dedupKey(scope, group, id string) string {
	if scope == "messageGroup" {
		return group + "\x00" + id
	}
	return id
}

// fifoRow is what ordering needs of a FIFO queue's message.
type fifoRow struct {
	Group    string
	Visible  bool // not delayed, not in flight
	InFlight bool // received and still invisible
}

// fifoPick chooses up to max messages to hand out, given the queue's
// messages oldest first. A group with a message in flight gives out nothing
// (one batch per group at a time), and a delayed message holds back the ones
// after it in its group. One call can return several messages of a group, in order.
func fifoPick(rows []fifoRow, max int) []int {
	blocked := map[string]bool{}
	for _, r := range rows {
		if r.InFlight {
			blocked[r.Group] = true
		}
	}
	var picked []int
	for i, r := range rows {
		if blocked[r.Group] {
			continue
		}
		if !r.Visible {
			blocked[r.Group] = true
			continue
		}
		if len(picked) < max {
			picked = append(picked, i)
		}
	}
	return picked
}

func fifoSeqNumber(n int64) string { return fmt.Sprintf("%018d", 100000000000000000+n) }

// newHandle is a receipt handle: opaque to callers, but it carries the
// message id so a delete finds the message without a lookup by handle.
func newHandle(id, random string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id + ":" + random))
}

// decodeHandle returns the message id a receipt handle was made for.
func decodeHandle(h string) (id string, ok bool) {
	b, err := base64.RawURLEncoding.DecodeString(h)
	if err != nil {
		return "", false
	}
	id, _, ok = strings.Cut(string(b), ":")
	return id, ok && id != ""
}

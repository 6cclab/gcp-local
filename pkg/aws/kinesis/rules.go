package kinesis

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

const iteratorLifetime = 5 * time.Minute
const pageLifetime = 5 * time.Minute

var hashSpace = new(big.Int).Lsh(big.NewInt(1), 128)

type shard struct {
	ID               string
	Low, High        string
	Parent, Adjacent string
	Opened           int64
	Closed           *int64
	Last             int64
	WriteWindow      writeWindow
}

type writeWindow struct {
	Second         int64
	Records, Bytes int
}

func (w writeWindow) take(now int64, bytes int) (writeWindow, bool) {
	second := now / 1000
	if w.Second != second {
		w = writeWindow{Second: second}
	}
	if w.Records >= 1000 || w.Bytes+bytes > maxRecordBytes {
		return w, false
	}
	w.Records++
	w.Bytes += bytes
	return w, true
}

func (sh shard) wire() object {
	seq := object{"StartingSequenceNumber": sequence(1)}
	v := object{"ShardId": sh.ID, "HashKeyRange": sh.hashRange(), "SequenceNumberRange": seq}
	if sh.Closed != nil {
		seq["EndingSequenceNumber"] = sequence(max(1, sh.Last))
	}
	if sh.Parent != "" {
		v["ParentShardId"] = sh.Parent
	}
	if sh.Adjacent != "" {
		v["AdjacentParentShardId"] = sh.Adjacent
	}
	return v
}

func (sh shard) hashRange() object {
	return object{"StartingHashKey": sh.Low, "EndingHashKey": sh.High}
}

func sequence(n int64) string { return strconv.FormatInt(n, 10) }

func parseSequence(raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 || sequence(n) != raw {
		return 0, invalid("Invalid sequence number: %s", raw)
	}
	return n, nil
}

func hashInt(key string) *big.Int {
	n, _ := new(big.Int).SetString(key, 10)
	return n
}

func parseHash(key string) (*big.Int, error) {
	n := hashInt(key)
	if n == nil || n.Sign() < 0 || n.Cmp(hashSpace) >= 0 || strings.HasPrefix(key, "+") || strings.HasPrefix(key, "-") {
		return nil, invalid("Invalid hash key: %s", key)
	}
	return n, nil
}

func partitionHash(key, explicit string) (*big.Int, error) {
	if explicit != "" {
		return parseHash(explicit)
	}
	digest := md5.Sum([]byte(key))
	return new(big.Int).SetBytes(digest[:]), nil
}

func routingShard(shards []shard, hash *big.Int) *shard {
	for i := range shards {
		sh := &shards[i]
		if sh.Closed == nil && hash.Cmp(hashInt(sh.Low)) >= 0 && hash.Cmp(hashInt(sh.High)) <= 0 {
			return sh
		}
	}
	return nil
}

func boundary(i, count int) *big.Int {
	return new(big.Int).Quo(new(big.Int).Mul(hashSpace, big.NewInt(int64(i))), big.NewInt(int64(count)))
}

func previous(n *big.Int) string { return new(big.Int).Sub(n, big.NewInt(1)).String() }

func appendShard(shards []shard, low, high, parent, adjacent string, now int64) []shard {
	return append(shards, shard{ID: fmt.Sprintf("shardId-%012d", len(shards)), Low: low,
		High: high, Parent: parent, Adjacent: adjacent, Opened: now})
}

func initialShards(count int, now int64) []shard {
	shards := make([]shard, 0, count)
	for i := range count {
		shards = appendShard(shards, boundary(i, count).String(), previous(boundary(i+1, count)), "", "", now)
	}
	return shards
}

func split(shards []shard, i int, key *big.Int, now int64) []shard {
	parent := shards[i]
	shards[i].Closed = &now
	shards = appendShard(shards, parent.Low, previous(key), parent.ID, "", now)
	return appendShard(shards, key.String(), parent.High, parent.ID, "", now)
}

func adjacent(left, right shard) bool {
	return left.High == previous(hashInt(right.Low))
}

func merge(shards []shard, left, right int, now int64) []shard {
	a, b := shards[left], shards[right]
	shards[left].Closed, shards[right].Closed = &now, &now
	return appendShard(shards, a.Low, b.High, a.ID, b.ID, now)
}

func openShards(shards []shard) []int {
	indices := make([]int, 0, len(shards))
	for i, sh := range shards {
		if sh.Closed == nil {
			indices = append(indices, i)
		}
	}
	slices.SortFunc(indices, func(i, j int) int { return hashInt(shards[i].Low).Cmp(hashInt(shards[j].Low)) })
	return indices
}

func uniformScale(shards []shard, count int, now int64) []shard {
	// Split at the desired boundaries first, then merge inside each range.
	// Every child has at most two parents, including when boundaries shift.
	for i := 1; i < count; i++ {
		key := boundary(i, count)
		parent := routingShard(shards, key)
		if parent.Low != key.String() {
			shards = split(shards, shardIndex(shards, parent.ID), key, now)
		}
	}
	open := openShards(shards)
	start := 0
	for i := 1; i <= count; i++ {
		end := previous(boundary(i, count))
		left := open[start]
		for shards[left].High != end {
			start++
			shards = merge(shards, left, open[start], now)
			left = len(shards) - 1
		}
		start++
	}
	return shards
}

func shardIndex(shards []shard, id string) int {
	return slices.IndexFunc(shards, func(sh shard) bool { return sh.ID == id })
}

type cursor struct {
	Kind      string
	Location  location
	StreamID  string
	After     string
	Seq       int64
	Timestamp *int64
	Filter    string
	Expires   int64
}

func encodeCursor(key string, c cursor) string {
	data, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), data...))
}

func decodeCursor(key, token, kind string, now time.Time) (cursor, error) {
	var c cursor
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(data) <= sha256.Size {
		return c, invalid("Invalid %s.", kind)
	}
	signature, body := data[:sha256.Size], data[sha256.Size:]
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)
	if !hmac.Equal(signature, mac.Sum(nil)) || json.Unmarshal(body, &c) != nil || c.Kind != kind {
		return c, invalid("Invalid %s.", kind)
	}
	if now.UnixMilli() >= c.Expires {
		if kind == "ShardIterator" {
			return c, apiError("ExpiredIteratorException", "Iterator has expired.")
		}
		return c, apiError("ExpiredNextTokenException", "NextToken has expired.")
	}
	return c, nil
}

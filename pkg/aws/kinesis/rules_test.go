package kinesis

import (
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestHashRoutingRule(t *testing.T) {
	shards := initialShards(2, 0)
	tests := []struct {
		key, explicit string
		index         int
	}{
		{"alpha", "", 0}, {"beta", "", 1}, {"", "0", 0},
		{"", "170141183460469231731687303715884105727", 0},
		{"", "170141183460469231731687303715884105728", 1},
		{"", "340282366920938463463374607431768211455", 1},
	}
	for _, tt := range tests {
		hash, err := partitionHash(tt.key, tt.explicit)
		if err != nil {
			t.Fatal(err)
		}
		if got := routingShard(shards, hash); got == nil || got.ID != shards[tt.index].ID {
			t.Errorf("key=%q explicit=%q routed to %+v, want %s", tt.key, tt.explicit, got, shards[tt.index].ID)
		}
	}
	for _, invalidKey := range []string{"-1", "+1", "abc", hashSpace.String()} {
		if _, err := partitionHash("alpha", invalidKey); err == nil {
			t.Errorf("accepted invalid explicit key %q", invalidKey)
		}
	}
}

func TestSequenceRule(t *testing.T) {
	for _, n := range []int64{1, 10, 100, 1<<63 - 1} {
		parsed, err := parseSequence(sequence(n))
		if parsed != n || err != nil {
			t.Errorf("sequence %d round trip = %d, %v", n, parsed, err)
		}
	}
	for _, raw := range []string{"0", "-1", "01", "1e3", "9223372036854775808"} {
		if _, err := parseSequence(raw); err == nil {
			t.Errorf("accepted sequence %q", raw)
		}
	}
	for _, tt := range []struct {
		kind, input string
		want        int64
	}{
		{"TRIM_HORIZON", "", 0}, {"LATEST", "", 9}, {"AT_SEQUENCE_NUMBER", "6", 5}, {"AFTER_SEQUENCE_NUMBER", "6", 6},
	} {
		pos, ts, err := iteratorPosition(shard{Last: 9}, &iteratorInput{ShardIteratorType: tt.kind, StartingSequenceNumber: tt.input})
		if pos != tt.want || ts != nil || err != nil {
			t.Errorf("%s = %d %v %v", tt.kind, pos, ts, err)
		}
	}
}

func TestIteratorRule(t *testing.T) {
	now := time.Unix(42, 0)
	ts := now.UnixMilli()
	want := cursor{Kind: "ShardIterator", Location: location{"123", "test", "data"}, StreamID: "generation", After: "shard", Seq: 2,
		Timestamp: &ts, Expires: now.Add(iteratorLifetime).UnixMilli()}
	token := encodeCursor("secret", want)
	got, err := decodeCursor("secret", token, want.Kind, now.Add(iteratorLifetime-time.Millisecond))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %+v, %v, want %+v", got, err, want)
	}
	_, err = decodeCursor("secret", token, want.Kind, now.Add(iteratorLifetime))
	if err == nil || protocol.AsError(err).Code != "ExpiredIteratorException" {
		t.Fatalf("at expiry: %v", err)
	}
	for _, bad := range []string{"bad token", encodeCursor("wrong key", want)} {
		if _, err := decodeCursor("secret", bad, want.Kind, now); err == nil {
			t.Errorf("accepted invalid token %q", bad)
		}
	}
	if _, err := decodeCursor("secret", token, "ListShards", now); err == nil {
		t.Error("accepted iterator as a shard page cursor")
	}
}

func TestReshardRule(t *testing.T) {
	for _, counts := range [][2]int{{2, 4}, {2, 3}, {3, 2}, {4, 2}, {2, 1}, {7, 13}} {
		start, target := counts[0], counts[1]
		shards := uniformScale(initialShards(start, 0), target, 1)
		open := openShards(shards)
		if len(open) != target {
			t.Fatalf("%v: got %d open shards", counts, len(open))
		}
		for i, index := range open {
			sh := shards[index]
			wantLow, wantHigh := boundary(i, target).String(), previous(boundary(i+1, target))
			if sh.Low != wantLow || sh.High != wantHigh {
				t.Errorf("%v: range %d = %s..%s, want %s..%s", counts, i, sh.Low, sh.High, wantLow, wantHigh)
			}
			for _, hash := range []*big.Int{hashInt(sh.Low), hashInt(sh.High)} {
				if got := routingShard(shards, hash); got != &shards[index] {
					t.Errorf("%v: boundary %v routed to %v", counts, hash, got)
				}
			}
		}
		for _, sh := range shards[start:] {
			for _, parent := range []string{sh.Parent, sh.Adjacent} {
				if parent != "" {
					i := shardIndex(shards, parent)
					if i < 0 || shards[i].Closed == nil || *shards[i].Closed != sh.Opened {
						t.Errorf("%v: invalid parent %q for %s", counts, parent, sh.ID)
					}
				}
			}
		}
	}
}

func TestWriteThroughputRule(t *testing.T) {
	var window writeWindow
	for range 1000 {
		next, ok := window.take(999, 1)
		if !ok {
			t.Fatal("record throttled before reaching the per-second limit")
		}
		window = next
	}
	if _, ok := window.take(999, 1); ok {
		t.Fatal("accepted a 1001st record in one second")
	}
	window, ok := window.take(1000, maxRecordBytes)
	if !ok || window.Records != 1 || window.Bytes != maxRecordBytes {
		t.Fatalf("new window: %+v, %v", window, ok)
	}
	if _, ok := window.take(1000, 1); ok {
		t.Fatal("accepted bytes above the per-second limit")
	}
}

func TestShardFilterRule(t *testing.T) {
	opened := time.Unix(100, 0)
	scaled := opened.Add(time.Second)
	now := opened.Add(2 * time.Second)
	st := &stream{Created: opened.UnixMilli(), Retention: 24}
	st.Shards = uniformScale(initialShards(2, opened.UnixMilli()), 4, scaled.UnixMilli())
	for _, tt := range []struct {
		filter shardFilter
		want   []string
	}{
		{shardFilter{Type: "AFTER_SHARD_ID", ShardId: st.Shards[3].ID}, []string{st.Shards[4].ID, st.Shards[5].ID}},
		{shardFilter{Type: "AT_TRIM_HORIZON"}, []string{st.Shards[0].ID, st.Shards[1].ID}},
		{shardFilter{Type: "AT_LATEST"}, []string{st.Shards[2].ID, st.Shards[3].ID, st.Shards[4].ID, st.Shards[5].ID}},
		{shardFilter{Type: "AT_TIMESTAMP", Timestamp: protocol.TimePtr(scaled)}, []string{st.Shards[2].ID, st.Shards[3].ID, st.Shards[4].ID, st.Shards[5].ID}},
		{shardFilter{Type: "FROM_TIMESTAMP", Timestamp: protocol.TimePtr(opened)}, []string{
			st.Shards[0].ID, st.Shards[1].ID, st.Shards[2].ID, st.Shards[3].ID, st.Shards[4].ID, st.Shards[5].ID,
		}},
	} {
		c := cursor{}
		if err := setShardFilter(&c, &tt.filter, now, st); err != nil {
			t.Fatal(err)
		}
		page, _ := shardPage(st.Shards, c.After, 100, func(sh shard) bool { return shardMatches(sh, c) })
		var got []string
		for _, sh := range page {
			got = append(got, sh["ShardId"].(string))
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.filter.Type, got, tt.want)
		}
	}
}

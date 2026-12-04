package firehose

import (
	"testing"
	"time"
)

func TestFlushDue(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	h := Hints{SizeMB: 5, IntervalSec: 300}
	cases := []struct {
		name string
		b    Buffered
		hint Hints
		now  time.Time
		want bool
	}{
		{"empty buffer never flushes", Buffered{}, h, t0.Add(time.Hour), false},
		{"fresh and small", Buffered{Records: 1, Bytes: 10, Oldest: t0}, h, t0.Add(299 * time.Second), false},
		{"interval reached", Buffered{Records: 1, Bytes: 10, Oldest: t0}, h, t0.Add(300 * time.Second), true},
		{"interval passed", Buffered{Records: 1, Bytes: 10, Oldest: t0}, h, t0.Add(time.Hour), true},
		{"one byte under the size", Buffered{Records: 1, Bytes: 5<<20 - 1, Oldest: t0}, h, t0, false},
		{"size reached", Buffered{Records: 1, Bytes: 5 << 20, Oldest: t0}, h, t0, true},
		{"size over", Buffered{Records: 9, Bytes: 6 << 20, Oldest: t0}, h, t0, true},
		{"small hints", Buffered{Records: 1, Bytes: 1 << 20, Oldest: t0}, Hints{1, 60}, t0, true},
		{"short interval", Buffered{Records: 1, Bytes: 1, Oldest: t0}, Hints{128, 60}, t0.Add(time.Minute), true},
	}
	for _, c := range cases {
		if got := FlushDue(c.b, c.hint, c.now); got != c.want {
			t.Errorf("%s: FlushDue = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestObjectKey(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 5, 7, 0, time.UTC)
	const id = "0b8f9c1e-1111-2222-3333-444455556666"
	cases := []struct {
		name, prefix, ext, want string
	}{
		{"no prefix", "", "", "2026/12/04/09/events-1-2026-12-04-09-05-07-" + id},
		{"prefix", "logs/", "", "logs/2026/12/04/09/events-1-2026-12-04-09-05-07-" + id},
		{"extension", "logs/", ".gz", "logs/2026/12/04/09/events-1-2026-12-04-09-05-07-" + id + ".gz"},
		{"timestamp expression replaces the date folders", "year=!{timestamp:yyyy}/month=!{timestamp:MM}/", "", "year=2026/month=12/events-1-2026-12-04-09-05-07-" + id},
		{"timestamp with several parts", "!{timestamp:yyyy/MM/dd/HH}/x/", "", "2026/12/04/09/x/events-1-2026-12-04-09-05-07-" + id},
		{"random string", "p-!{firehose:random-string}/", "", "p-0b8f9c1e111/events-1-2026-12-04-09-05-07-" + id},
		{"other firehose expressions are empty", "a/!{firehose:error-output-type}b/", "", "a/b/events-1-2026-12-04-09-05-07-" + id},
	}
	for _, c := range cases {
		if got := ObjectKey(c.prefix, "events", 1, now, id, c.ext); got != c.want {
			t.Errorf("%s: ObjectKey = %q, want %q", c.name, got, c.want)
		}
	}
	local := time.Date(2026, 12, 4, 23, 5, 7, 0, time.FixedZone("x", -5*3600))
	if got := ObjectKey("", "s", 3, local, "i", ""); got != "2026/12/05/04/s-3-2026-12-05-04-05-07-i" {
		t.Errorf("key for a non-UTC time = %q, want it in UTC", got)
	}
}

func TestDecodeKinesisRecord(t *testing.T) {
	rec, err := decodeKinesisRecord([]byte(`{"Data":"AP8K","SequenceNumber":"42","ApproximateArrivalTimestamp":123.25,"PartitionKey":"key"}`))
	if err != nil || rec.SequenceNumber != "42" || rec.Arrival.UnixMilli() != 123250 || string(rec.Data) != "\x00\xff\n" {
		t.Fatalf("record = %+v, err = %v", rec, err)
	}
	if _, err := decodeKinesisRecord([]byte(`{"Data":"*"}`)); err == nil {
		t.Fatal("invalid base64 was accepted")
	}
}

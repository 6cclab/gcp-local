package firehose

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Default buffering hints of an S3 destination.
const (
	DefaultSizeMB      = 5
	DefaultIntervalSec = 300
)

// Buffered is what a stream holds that hasn't been delivered.
type Buffered struct {
	Records int
	Bytes   int64
	Oldest  time.Time // when the first buffered record arrived
}

// Hints are a destination's BufferingHints.
type Hints struct{ SizeMB, IntervalSec int }

// FlushDue reports whether the buffer should be written out: it has reached
// SizeInMBs, or IntervalInSeconds have passed since its first record.
func FlushDue(b Buffered, h Hints, now time.Time) bool {
	if b.Records == 0 {
		return false
	}
	if b.Bytes >= int64(h.SizeMB)<<20 {
		return true
	}
	return now.Sub(b.Oldest) >= time.Duration(h.IntervalSec)*time.Second
}

// ObjectKey is the S3 key of a delivered batch. With no custom prefix it is
// AWS's default: prefix + YYYY/MM/DD/HH/ + name-version-YYYY-MM-DD-HH-MM-SS-id.
// A prefix with !{timestamp:...} or !{firehose:...} expressions replaces the
// date folders, as in AWS; the object name stays. ext is a file extension
// like ".gz", or "".
func ObjectKey(prefix, stream string, version int, now time.Time, id, ext string) string {
	now = now.UTC()
	name := fmt.Sprintf("%s-%d-%s-%s%s", stream, version, now.Format("2006-01-02-15-04-05"), id, ext)
	if strings.Contains(prefix, "!{") {
		return expandPrefix(prefix, now, id) + name
	}
	return prefix + now.Format("2006/01/02/15/") + name
}

// PartitionedObjectKey is the S3 key of a dynamically partitioned batch. The
// prefix is a full custom prefix, so it gets no date folders.
func PartitionedObjectKey(prefix, stream string, version int, now time.Time, id, ext string) string {
	now = now.UTC()
	name := fmt.Sprintf("%s-%d-%s-%s%s", stream, version, now.Format("2006-01-02-15-04-05"), id, ext)
	return expandPrefix(prefix, now, id) + name
}

var prefixExpr = regexp.MustCompile(`!\{(timestamp|firehose):([^}]*)\}`)

// javaLayout turns the date-time pattern letters Firehose accepts into Go's.
var javaLayout = strings.NewReplacer("yyyy", "2006", "yy", "06", "MM", "01", "dd", "02", "HH", "15", "mm", "04", "ss", "05")

func expandPrefix(prefix string, now time.Time, id string) string {
	return prefixExpr.ReplaceAllStringFunc(prefix, func(m string) string {
		parts := prefixExpr.FindStringSubmatch(m)
		switch parts[1] {
		case "timestamp":
			return now.Format(javaLayout.Replace(parts[2]))
		default:
			if parts[2] == "random-string" {
				return strings.ReplaceAll(id, "-", "")[:11]
			}
			return ""
		}
	})
}

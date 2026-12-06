package gcplocal

import (
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestBackupExpiry(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, offset := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		if got, want := Expired(now, timestamppb.New(now.Add(offset))), offset <= 0; got != want {
			t.Errorf("expiration offset %v: got %v, want %v", offset, got, want)
		}
	}
	if Expired(now, nil) {
		t.Fatal("a record without an expiration was expired")
	}
}

package bigquery

import (
	"testing"
	"time"
)

func TestTransferSchedule(t *testing.T) {
	for _, tc := range []struct{ spec, after, next string }{
		{"every 5 minutes", "2026-12-04T23:57:00Z", "2026-12-05T00:02:00Z"},
		{"every 6 hours", "2026-12-04T20:01:00Z", "2026-12-05T02:01:00Z"},
		{"every day 00:00", "2026-12-04T00:00:00Z", "2026-12-05T00:00:00Z"},
		{"every mon 23:30", "2026-12-04T21:00:00Z", "2026-12-07T23:30:00Z"},
		{"every hour on mon,tue,wed,thu,fri", "2026-12-04T23:00:00Z", "2026-12-07T00:00:00Z"},
		{"every 15 minutes from 09:00 to 12:00", "2026-12-04T11:59:00Z", "2026-12-04T12:00:00Z"},
		{"1st,3rd monday of month 15:30", "2026-12-08T21:00:00Z", "2026-12-21T15:30:00Z"},
		{"every wed,fri of jan,jun 13:15", "2026-12-04T21:00:00Z", "2027-01-01T13:15:00Z"},
		{"first sunday of quarter 00:00", "2026-12-04T21:00:00Z", "2027-01-03T00:00:00Z"},
		{"31 of jan,mar 07:30", "2027-02-01T00:00:00Z", "2027-03-31T07:30:00Z"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			s, err := parseSchedule(tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			after, err := time.Parse(time.RFC3339, tc.after)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.next(after).Format(time.RFC3339); got != tc.next {
				t.Errorf("got %s, want %s", got, tc.next)
			}
		})
	}
	for _, spec := range []string{"every 4 minutes", "every 0 hours", "daily 25:00", "every pizza", "every tue of december 15:61", "every 5 minutes from 20:00 to 10:00"} {
		if _, err := parseSchedule(spec); err == nil {
			t.Errorf("accepted %q", spec)
		}
	}
}

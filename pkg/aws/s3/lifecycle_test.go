package s3

import (
	"encoding/xml"
	"testing"
	"time"
)

func TestLifecycleFilter(t *testing.T) {
	var config lifecycleConfiguration
	err := xml.Unmarshal([]byte(`<LifecycleConfiguration>
		<Rule><Prefix>legacy/</Prefix></Rule>
		<Rule><Filter><Tag><Key>flag</Key><Value></Value></Tag></Filter></Rule>
		<Rule><Filter><And><Prefix>logs/</Prefix><Tag><Key>tier</Key><Value>cold</Value></Tag>
		<ObjectSizeGreaterThan>10</ObjectSizeGreaterThan><ObjectSizeLessThan>20</ObjectSizeLessThan></And></Filter></Rule>
	</LifecycleConfiguration>`), &config)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rule int
		key  string
		tags map[string]string
		size int64
		want bool
	}{
		{0, "legacy/report", nil, 0, true},
		{0, "older/report", nil, 0, false},
		{1, "report", nil, 0, false},
		{1, "report", map[string]string{"flag": ""}, 0, true},
		{2, "logs/report", map[string]string{"tier": "cold"}, 11, true},
		{2, "logs/report", map[string]string{"tier": "warm"}, 11, false},
		{2, "other/report", map[string]string{"tier": "cold"}, 11, false},
		{2, "logs/report", map[string]string{"tier": "cold"}, 10, false},
		{2, "logs/report", map[string]string{"tier": "cold"}, 20, false},
	} {
		if got := config.Rules[tc.rule].filter().matches(tc.key, tc.tags, tc.size); got != tc.want {
			t.Errorf("rule %d matching %s, %v, %d = %v, want %v", tc.rule, tc.key, tc.tags, tc.size, got, tc.want)
		}
	}
}

func TestLifecycleDue(t *testing.T) {
	one := 1
	start := time.Date(2026, 12, 4, 22, 45, 0, 0, time.FixedZone("EST", -5*60*60))
	want := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	if got := lifecycleDue(start, &one, time.Time{}); got != want {
		t.Fatalf("rounded date = %s, want %s", got, want)
	}
	if due(want.Add(-time.Millisecond), want) || !due(want, want) {
		t.Fatal("lifecycle action must become due at midnight")
	}
	if got := lifecycleDue(want.AddDate(0, 0, -2), &one, time.Time{}); got != want {
		t.Fatalf("date for midnight creation = %s, want %s", got, want)
	}
	if got := lifecycleDue(start, nil, want); got != want {
		t.Fatalf("explicit date = %s, want %s", got, want)
	}
}

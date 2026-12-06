package storage

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func fields(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func codeOf(err error) int {
	if err == nil {
		return 0
	}
	return asAPIError(err).Code
}

func TestRulesOf(t *testing.T) {
	r := rulesOf(true, fields(t, `{
		"retentionPolicy": {"retentionPeriod": "3600", "isLocked": true},
		"defaultEventBasedHold": true,
		"softDeletePolicy": {"retentionDurationSeconds": "86400"},
		"objectRetention": {"mode": "Enabled"},
		"encryption": {"defaultKmsKeyName": "k"}}`))
	want := bucketRules{Versioning: true, RetentionPeriod: time.Hour, RetentionLocked: true, DefaultEventHold: true,
		SoftDelete: 24 * time.Hour, ObjectRetention: true, DefaultKMSKey: "k"}
	if r != want {
		t.Errorf("got %+v, want %+v", r, want)
	}
	// A bucket that never set soft delete has the default; "0" turns it off.
	if got := rulesOf(false, nil).SoftDelete; got != 7*24*time.Hour {
		t.Errorf("default soft delete %v", got)
	}
	if got := rulesOf(false, fields(t, `{"softDeletePolicy":{"retentionDurationSeconds":"0"}}`)).SoftDelete; got != 0 {
		t.Errorf("soft delete off: %v", got)
	}
	// The period is a number in some clients.
	if got := rulesOf(false, fields(t, `{"retentionPolicy":{"retentionPeriod":60}}`)).RetentionPeriod; got != time.Minute {
		t.Errorf("numeric period: %v", got)
	}
}

func TestBucketProtectionRetentionPolicy(t *testing.T) {
	later := t0.Add(time.Hour)
	policy := func(period string, extra string) map[string]json.RawMessage {
		return fields(t, `{"retentionPolicy":{"retentionPeriod":"`+period+`"`+extra+`}}`)
	}
	effective := func(m map[string]json.RawMessage) string {
		var p struct{ EffectiveTime string }
		json.Unmarshal(m["retentionPolicy"], &p)
		return p.EffectiveTime
	}

	// A new policy takes effect now; resending it unchanged keeps its time; a new period restarts it.
	created, err := bucketProtection(nil, policy("60", ""), t0)
	if err != nil || effective(created) != formatTime(t0) {
		t.Fatalf("create: %v, %s", err, created["retentionPolicy"])
	}
	same, _ := bucketProtection(created, policy("60", ""), later)
	if effective(same) != formatTime(t0) {
		t.Errorf("unchanged policy restamped: %s", same["retentionPolicy"])
	}
	changed, _ := bucketProtection(created, policy("120", ""), later)
	if effective(changed) != formatTime(later) {
		t.Errorf("changed policy kept its time: %s", changed["retentionPolicy"])
	}

	// isLocked is never taken from the client.
	forged, _ := bucketProtection(nil, policy("60", `,"isLocked":true`), t0)
	if rulesOf(false, forged).RetentionLocked {
		t.Error("a client locked its own policy through the body")
	}

	// Bounds.
	for _, bad := range []string{"0", "-5", "abc", "3155760001"} {
		if _, err := bucketProtection(nil, policy(bad, ""), t0); codeOf(err) != 400 {
			t.Errorf("period %q: %v", bad, err)
		}
	}

	// Locked: grows, never shrinks or goes, and stays locked.
	locked := fields(t, `{"retentionPolicy":{"retentionPeriod":"3600","isLocked":true,"effectiveTime":"x"}}`)
	if _, err := bucketProtection(locked, policy("3599", ""), t0); codeOf(err) != 403 {
		t.Errorf("shortening a locked policy: %v", err)
	}
	if _, err := bucketProtection(locked, map[string]json.RawMessage{}, t0); codeOf(err) != 403 {
		t.Errorf("removing a locked policy: %v", err)
	}
	grown, err := bucketProtection(locked, policy("7200", ""), t0)
	if err != nil || !rulesOf(false, grown).RetentionLocked || rulesOf(false, grown).RetentionPeriod != 2*time.Hour {
		t.Errorf("growing a locked policy: %v, %s", err, grown["retentionPolicy"])
	}
	// Unlocked: free to go.
	if _, err := bucketProtection(created, map[string]json.RawMessage{}, t0); err != nil {
		t.Errorf("removing an unlocked policy: %v", err)
	}
}

func TestBucketProtectionSoftDeleteAndObjectRetention(t *testing.T) {
	for _, bad := range []string{"1", "86400", "604799", "7776001", "x"} {
		_, err := bucketProtection(nil, fields(t, `{"softDeletePolicy":{"retentionDurationSeconds":"`+bad+`"}}`), t0)
		if codeOf(err) != 400 {
			t.Errorf("soft delete %q: %v", bad, err)
		}
	}
	// Go clients leave a zero duration out of the JSON: that's "off".
	off, err := bucketProtection(nil, fields(t, `{"softDeletePolicy":{"effectiveTime":"2026-12-04T12:00:00.000Z"}}`), t0)
	if err != nil || rulesOf(false, off).SoftDelete != 0 {
		t.Errorf("policy without a duration: %v, %+v", err, rulesOf(false, off))
	}
	for _, ok := range []string{"0", "604800", "7776000"} {
		if _, err := bucketProtection(nil, fields(t, `{"softDeletePolicy":{"retentionDurationSeconds":"`+ok+`"}}`), t0); err != nil {
			t.Errorf("soft delete %q: %v", ok, err)
		}
	}

	// Object retention can be turned on, never off.
	on, _ := bucketProtection(nil, fields(t, `{"objectRetention":{"mode":"Enabled"}}`), t0)
	if !rulesOf(false, on).ObjectRetention {
		t.Error("object retention not enabled")
	}
	still, _ := bucketProtection(on, map[string]json.RawMessage{}, t0)
	if !rulesOf(false, still).ObjectRetention {
		t.Error("object retention turned off by a patch")
	}
	disabled, _ := bucketProtection(nil, fields(t, `{"objectRetention":{"mode":"Disabled"}}`), t0)
	if rulesOf(false, disabled).ObjectRetention {
		t.Error("Disabled mode counted as enabled")
	}
}

func TestRenderBucketFieldsShowsTheSoftDeleteDefault(t *testing.T) {
	got := renderBucketFields(nil, t0)
	var p struct{ RetentionDurationSeconds, EffectiveTime string }
	json.Unmarshal(got["softDeletePolicy"], &p)
	if p.RetentionDurationSeconds != "604800" || p.EffectiveTime != formatTime(t0) {
		t.Errorf("default %s", got["softDeletePolicy"])
	}
	stored := fields(t, `{"softDeletePolicy":{"retentionDurationSeconds":"0"}}`)
	if string(renderBucketFields(stored, t0)["softDeletePolicy"]) != string(stored["softDeletePolicy"]) {
		t.Error("a stored policy was replaced by the default")
	}
}

func TestRetentionExpiry(t *testing.T) {
	r := bucketRules{RetentionPeriod: time.Hour}
	released := t0.Add(5 * time.Hour)
	for name, tc := range map[string]struct {
		rules bucketRules
		obj   objectState
		want  time.Time
		ok    bool
	}{
		"from creation":                         {r, objectState{Created: t0}, t0.Add(time.Hour), true},
		"no policy":                             {bucketRules{}, objectState{Created: t0}, time.Time{}, false},
		"event hold: no clock yet":              {r, objectState{Created: t0, EventHold: true}, time.Time{}, false},
		"released: clock starts then":           {r, objectState{Created: t0, EventReleased: &released}, released.Add(time.Hour), true},
		"temporary hold doesn't stop the clock": {r, objectState{Created: t0, TemporaryHold: true}, t0.Add(time.Hour), true},
	} {
		got, ok := tc.rules.retentionExpiry(tc.obj)
		if ok != tc.ok || !got.Equal(tc.want) {
			t.Errorf("%s: got %v %v, want %v %v", name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestDeleteBlocker(t *testing.T) {
	r := bucketRules{RetentionPeriod: time.Hour}
	until := func(mode string, d time.Duration) *objectRetention {
		return &objectRetention{Mode: mode, RetainUntilTime: t0.Add(d).Format(time.RFC3339)}
	}
	cases := []struct {
		name     string
		obj      objectState
		now      time.Time
		archive  bool
		override bool
		want     string // message fragment; "" = allowed
	}{
		{"free", objectState{Created: t0.Add(-2 * time.Hour)}, t0, false, false, ""},
		{"temporary hold", objectState{Created: t0.Add(-2 * time.Hour), TemporaryHold: true}, t0, false, false, "Temporary hold"},
		{"temporary hold blocks archiving", objectState{Created: t0.Add(-2 * time.Hour), TemporaryHold: true}, t0, true, false, "Temporary hold"},
		{"event hold", objectState{Created: t0.Add(-2 * time.Hour), EventHold: true}, t0, false, false, "Event-Based hold"},
		{"inside retention", objectState{Created: t0}, t0.Add(time.Hour - time.Second), false, false, "bucket's retention policy"},
		{"retention names the time", objectState{Created: t0}, t0, false, false, formatTime(t0.Add(time.Hour))},
		{"at the expiry", objectState{Created: t0}, t0.Add(time.Hour), false, false, ""},
		{"retention blocks archiving", objectState{Created: t0}, t0, true, false, "bucket's retention policy"},
		{"object retention", objectState{Created: t0.Add(-2 * time.Hour), Retention: until("Unlocked", time.Minute)}, t0, false, false, "object retention"},
		{"object retention at expiry", objectState{Created: t0.Add(-2 * time.Hour), Retention: until("Locked", 0)}, t0, false, false, ""},
		{"object retention allows archiving", objectState{Created: t0.Add(-2 * time.Hour), Retention: until("Locked", time.Hour)}, t0, true, false, ""},
		{"override passes unlocked", objectState{Created: t0.Add(-2 * time.Hour), Retention: until("Unlocked", time.Hour)}, t0, false, true, ""},
		{"override doesn't pass locked", objectState{Created: t0.Add(-2 * time.Hour), Retention: until("Locked", time.Hour)}, t0, false, true, "object retention"},
		{"override doesn't pass a hold", objectState{Created: t0.Add(-2 * time.Hour), TemporaryHold: true, Retention: until("Unlocked", time.Hour)}, t0, false, true, "Temporary hold"},
	}
	for _, tc := range cases {
		err := r.deleteBlocker("b", "o", tc.obj, tc.now, tc.archive, tc.override)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (codeOf(err) != http.StatusForbidden || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: want 403 with %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestCheckProtectionChange(t *testing.T) {
	on := bucketRules{ObjectRetention: true}
	until := func(mode string, d time.Duration) *objectRetention {
		return &objectRetention{Mode: mode, RetainUntilTime: t0.Add(d).Format(time.RFC3339)}
	}
	st := func(r *objectRetention) objectState { return objectState{Retention: r} }
	cases := []struct {
		name     string
		rules    bucketRules
		prev     *objectState
		next     objectState
		override bool
		want     int // HTTP status; 0 = allowed
	}{
		{"new object, retention", on, nil, st(until("Unlocked", time.Hour)), false, 0},
		{"bucket without object retention", bucketRules{}, nil, st(until("Unlocked", time.Hour)), false, 400},
		{"bad mode", on, nil, st(until("Frozen", time.Hour)), false, 400},
		{"in the past", on, nil, st(until("Locked", -time.Hour)), false, 400},
		{"past 100 years", on, nil, st(until("Locked", 101*365*24*time.Hour)), false, 400},
		{"no time", on, nil, st(&objectRetention{Mode: "Locked"}), false, 400},
		{"with an event hold", on, nil, objectState{EventHold: true, Retention: until("Locked", time.Hour)}, false, 400},
		{"with a temporary hold", on, nil, objectState{TemporaryHold: true, Retention: until("Locked", time.Hour)}, false, 0},

		{"locked: extend", on, &objectState{Retention: until("Locked", time.Hour)}, st(until("Locked", 2*time.Hour)), false, 0},
		{"locked: reduce", on, &objectState{Retention: until("Locked", time.Hour)}, st(until("Locked", time.Minute)), true, 403},
		{"locked: remove", on, &objectState{Retention: until("Locked", time.Hour)}, st(nil), true, 403},
		{"locked: unlock", on, &objectState{Retention: until("Locked", time.Hour)}, st(until("Unlocked", 2*time.Hour)), true, 403},

		{"unlocked: extend", on, &objectState{Retention: until("Unlocked", time.Hour)}, st(until("Unlocked", 2*time.Hour)), false, 0},
		{"unlocked: reduce needs override", on, &objectState{Retention: until("Unlocked", time.Hour)}, st(until("Unlocked", time.Minute)), false, 403},
		{"unlocked: reduce with override", on, &objectState{Retention: until("Unlocked", time.Hour)}, st(until("Unlocked", time.Minute)), true, 0},
		{"unlocked: remove needs override", on, &objectState{Retention: until("Unlocked", time.Hour)}, st(nil), false, 403},
		{"unlocked: remove with override", on, &objectState{Retention: until("Unlocked", time.Hour)}, st(nil), true, 0},
		{"unlocked: lock needs override", on, &objectState{Retention: until("Unlocked", time.Hour)}, st(until("Locked", 2*time.Hour)), false, 403},
		{"unchanged retention isn't revalidated", on, &objectState{Retention: until("Locked", -time.Hour)}, st(until("Locked", -time.Hour)), false, 0},
		{"no retention at all", on, &objectState{}, objectState{TemporaryHold: true}, false, 0},
	}
	for _, tc := range cases {
		if got := codeOf(tc.rules.checkProtectionChange(tc.prev, tc.next, t0, tc.override)); got != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestCustomerKeyHeaders(t *testing.T) {
	key := strings.Repeat("k", 32)
	b64 := base64.StdEncoding.EncodeToString([]byte(key))
	h := func(algo, k, sum string) http.Header {
		hdr := http.Header{}
		hdr.Set("X-Goog-Encryption-Algorithm", algo)
		hdr.Set("X-Goog-Encryption-Key", k)
		if sum != "" {
			hdr.Set("X-Goog-Encryption-Key-Sha256", sum)
		}
		return hdr
	}
	if got, err := parseCustomerKey(http.Header{}, ""); got != nil || err != nil {
		t.Errorf("no headers: %v, %v", got, err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(b64)
	sum := sha256.Sum256(decoded)
	good, err := parseCustomerKey(h("AES256", b64, base64.StdEncoding.EncodeToString(sum[:])), "")
	if err != nil || good == nil || good.SHA256 == "" {
		t.Fatalf("good key: %+v, %v", good, err)
	}
	if again, _ := parseCustomerKey(h("AES256", b64, good.SHA256), ""); again == nil || again.SHA256 != good.SHA256 {
		t.Errorf("with the right hash: %+v", again)
	}
	for name, hdr := range map[string]http.Header{
		"algorithm":    h("AES128", b64, ""),
		"short key":    h("AES256", base64.StdEncoding.EncodeToString([]byte("short")), ""),
		"not base64":   h("AES256", "***", ""),
		"missing hash": h("AES256", b64, ""),
		"wrong hash":   h("AES256", b64, base64.StdEncoding.EncodeToString([]byte("nope"))),
	} {
		if _, err := parseCustomerKey(hdr, ""); codeOf(err) != 400 {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The copy source's key has its own headers.
	src := http.Header{}
	src.Set("X-Goog-Copy-Source-Encryption-Algorithm", "AES256")
	src.Set("X-Goog-Copy-Source-Encryption-Key", b64)
	src.Set("X-Goog-Copy-Source-Encryption-Key-Sha256", good.SHA256)
	if k, err := parseCustomerKey(src, "copy-source-"); err != nil || k == nil {
		t.Errorf("copy-source key: %v", err)
	}
	if k, _ := parseCustomerKey(src, ""); k != nil {
		t.Error("copy-source headers read as the request's key")
	}

	// What a read needs.
	other := &customerKey{SHA256: "other"}
	for name, tc := range map[string]struct {
		stored   string
		supplied *customerKey
		bad      bool
	}{
		"plain object, no key": {"", nil, false},
		"key, matching":        {good.SHA256, good, false},
		"key, none sent":       {good.SHA256, nil, true},
		"key, wrong one":       {good.SHA256, other, true},
		"plain, key sent":      {"", good, true},
	} {
		if err := checkCustomerKey(tc.stored, tc.supplied); (err != nil) != tc.bad || (err != nil && codeOf(err) != 400) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

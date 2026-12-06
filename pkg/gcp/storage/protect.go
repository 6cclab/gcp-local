package storage

// Data-protection rules of Cloud Storage: retention policies, holds, object
// retention, soft delete and customer-supplied keys. Pure functions over
// parsed values, so they can be unit-tested; the service applies them.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSoftDelete   = 7 * 24 * time.Hour
	minSoftDelete       = 7 * 24 * time.Hour
	maxSoftDelete       = 90 * 24 * time.Hour
	maxRetentionSeconds = 3155760000 // 100 years, as in GCS
)

func forbidden(msg string) error {
	return &apiError{Code: http.StatusForbidden, Reason: "forbidden", Message: msg, XMLCode: "AccessDenied"}
}

// ---- Bucket rules ----

// bucketRules are the parts of a bucket's configuration that decide what may
// happen to its objects.
type bucketRules struct {
	Location         string
	Autoclass        autoclassConfig
	HNS              bool
	Versioning       bool
	RetentionPeriod  time.Duration // 0: no retention policy
	RetentionLocked  bool
	DefaultEventHold bool
	SoftDelete       time.Duration // 0: soft delete is off
	ObjectRetention  bool          // objectRetention.mode is Enabled
	DefaultKMSKey    string
}

// int64Of reads a JSON int64, which Google APIs send as a string.
func int64Of(raw json.RawMessage) (int64, bool) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = strings.TrimSpace(string(raw))
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// rulesOf reads the rules from a bucket's versioning flag and stored fields.
// A bucket with no softDeletePolicy has the 7-day default.
func rulesOf(versioning bool, extra map[string]json.RawMessage) bucketRules {
	r := bucketRules{Versioning: versioning, SoftDelete: defaultSoftDelete, Autoclass: autoclassOf(extra), HNS: bucketFeatureEnabled(extra["hierarchicalNamespace"])}
	var rp struct {
		RetentionPeriod json.RawMessage `json:"retentionPeriod"`
		IsLocked        bool            `json:"isLocked"`
	}
	if json.Unmarshal(extra["retentionPolicy"], &rp) == nil {
		if n, ok := int64Of(rp.RetentionPeriod); ok && n > 0 {
			r.RetentionPeriod, r.RetentionLocked = time.Duration(n)*time.Second, rp.IsLocked
		}
	}
	json.Unmarshal(extra["defaultEventBasedHold"], &r.DefaultEventHold)
	var sd struct {
		Seconds json.RawMessage `json:"retentionDurationSeconds"`
	}
	if json.Unmarshal(extra["softDeletePolicy"], &sd) == nil {
		// A policy without a duration, as clients send one for 0, is off.
		n, _ := int64Of(sd.Seconds)
		r.SoftDelete = time.Duration(n) * time.Second
	}
	var or struct {
		Mode string `json:"mode"`
	}
	json.Unmarshal(extra["objectRetention"], &or)
	r.ObjectRetention = or.Mode == "Enabled"
	var enc struct {
		DefaultKMSKeyName string `json:"defaultKmsKeyName"`
	}
	json.Unmarshal(extra["encryption"], &enc)
	r.DefaultKMSKey = enc.DefaultKMSKeyName
	return r
}

// bucketProtection validates the data-protection fields of a bucket write and
// fills in what the server owns. prev is the bucket's stored fields (nil on
// create) and next the fields after the write. A retention policy is stamped
// with its effectiveTime when it is new or its period changed; isLocked only
// ever comes from lockRetentionPolicy. A locked policy can be extended, not
// shortened or removed.
func bucketProtection(prev, next map[string]json.RawMessage, now time.Time) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(next))
	for k, v := range next {
		out[k] = v
	}
	stamp := formatTime(now)

	// Retention policy.
	was := rulesOf(false, prev)
	if raw, ok := next["retentionPolicy"]; ok {
		var in struct {
			RetentionPeriod json.RawMessage `json:"retentionPeriod"`
		}
		n, okN := int64(0), false
		if json.Unmarshal(raw, &in) == nil {
			n, okN = int64Of(in.RetentionPeriod)
		}
		if !okN || n < 1 || n > maxRetentionSeconds {
			return nil, badRequest("invalid", fmt.Sprintf("Invalid retention period. Use a whole number of seconds from 1 to %d.", maxRetentionSeconds))
		}
		if was.RetentionLocked && time.Duration(n)*time.Second < was.RetentionPeriod {
			return nil, forbidden("The bucket's retention policy is locked. Its retention period can be increased, not reduced.")
		}
		policy := map[string]any{"retentionPeriod": strconv.FormatInt(n, 10), "effectiveTime": stamp}
		if was.RetentionPeriod == time.Duration(n)*time.Second {
			var old struct {
				EffectiveTime string `json:"effectiveTime"`
			}
			json.Unmarshal(prev["retentionPolicy"], &old)
			policy["effectiveTime"] = firstNonEmpty(old.EffectiveTime, stamp)
		}
		if was.RetentionLocked {
			policy["isLocked"] = true
		}
		out["retentionPolicy"], _ = json.Marshal(policy)
	} else if was.RetentionLocked {
		return nil, forbidden("The bucket's retention policy is locked. It can't be removed.")
	}

	// Soft delete policy.
	if raw, ok := next["softDeletePolicy"]; ok {
		var in struct {
			Seconds json.RawMessage `json:"retentionDurationSeconds"`
		}
		n, okN := int64(0), false
		if json.Unmarshal(raw, &in) == nil {
			n, okN = int64Of(in.Seconds)
			okN = okN || len(in.Seconds) == 0 // no duration: Go clients omit a zero
		}
		d := time.Duration(n) * time.Second
		if !okN || (d != 0 && (d < minSoftDelete || d > maxSoftDelete)) {
			return nil, badRequest("invalid", "Invalid soft delete retention duration. Use 0 to turn soft delete off, or 7 to 90 days in seconds (604800 to 7776000).")
		}
		var old struct {
			Seconds       json.RawMessage `json:"retentionDurationSeconds"`
			EffectiveTime string          `json:"effectiveTime"`
		}
		json.Unmarshal(prev["softDeletePolicy"], &old)
		effective := stamp
		if oldN, ok := int64Of(old.Seconds); ok && oldN == n && old.EffectiveTime != "" {
			effective = old.EffectiveTime
		}
		out["softDeletePolicy"], _ = json.Marshal(map[string]string{"retentionDurationSeconds": strconv.FormatInt(n, 10), "effectiveTime": effective})
	}

	// Object retention can be turned on, never off.
	if _, ok := prev["objectRetention"]; ok {
		out["objectRetention"] = prev["objectRetention"]
	} else if rulesOf(false, next).ObjectRetention {
		out["objectRetention"] = json.RawMessage(`{"mode":"Enabled"}`)
	} else {
		delete(out, "objectRetention")
	}
	return out, nil
}

// renderBucketFields adds the defaults a bucket shows without having stored
// them: soft delete is on for seven days from creation.
func renderBucketFields(extra map[string]json.RawMessage, created time.Time) map[string]json.RawMessage {
	if _, ok := extra["softDeletePolicy"]; ok {
		return extra
	}
	out := make(map[string]json.RawMessage, len(extra)+1)
	for k, v := range extra {
		out[k] = v
	}
	out["softDeletePolicy"], _ = json.Marshal(map[string]string{
		"retentionDurationSeconds": strconv.FormatInt(int64(defaultSoftDelete/time.Second), 10),
		"effectiveTime":            formatTime(created),
	})
	return out
}

// ---- Objects ----

// objectRetention is an object's own retention configuration.
type objectRetention struct {
	Mode            string `json:"mode"` // Unlocked or Locked
	RetainUntilTime string `json:"retainUntilTime"`
}

func (r *objectRetention) until() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, r.RetainUntilTime)
	return t
}

// objectState is what protects one object from deletion.
type objectState struct {
	Created       time.Time
	TemporaryHold bool
	EventHold     bool
	EventReleased *time.Time // when its event-based hold was last released
	Retention     *objectRetention
}

func stateOf(o *objectRecord) objectState { return stateFrom(o.Created, o.EventReleased, o.Extra) }

func stateFrom(created time.Time, released *time.Time, extra map[string]json.RawMessage) objectState {
	st := objectState{Created: created, EventReleased: released}
	json.Unmarshal(extra["temporaryHold"], &st.TemporaryHold)
	json.Unmarshal(extra["eventBasedHold"], &st.EventHold)
	if raw, ok := extra["retention"]; ok {
		var r objectRetention
		if json.Unmarshal(raw, &r) == nil && r.Mode != "" {
			st.Retention = &r
		}
	}
	return st
}

// retentionExpiry is when the bucket's retention policy lets go of an object:
// the retention period after its creation, or after its event-based hold was
// released. An object under an event-based hold has none yet.
func (r bucketRules) retentionExpiry(o objectState) (time.Time, bool) {
	if r.RetentionPeriod == 0 || o.EventHold {
		return time.Time{}, false
	}
	start := o.Created
	if o.EventReleased != nil {
		start = *o.EventReleased
	}
	return start.Add(r.RetentionPeriod), true
}

// deleteBlocker returns the 403 that stops an object being deleted or
// overwritten at now, or nil. archiving is a delete that only makes the live
// object noncurrent: object retention allows that, holds and the bucket's
// retention policy don't. overrideUnlocked lets a request pass Unlocked object
// retention; no request does today, because only a patch can override (it
// removes or reduces the retention, and the delete follows).
func (r bucketRules) deleteBlocker(bucket, name string, o objectState, now time.Time, archiving, overrideUnlocked bool) error {
	id := bucket + "/" + name
	if o.TemporaryHold {
		return forbidden(fmt.Sprintf("Object '%s' is under active Temporary hold and cannot be deleted, overwritten or archived until hold is removed.", id))
	}
	if o.EventHold {
		return forbidden(fmt.Sprintf("Object '%s' is under active Event-Based hold and cannot be deleted, overwritten or archived until hold is removed.", id))
	}
	if exp, ok := r.retentionExpiry(o); ok && now.Before(exp) {
		return forbidden(fmt.Sprintf("Object '%s' is subject to bucket's retention policy and cannot be deleted, overwritten or archived until %s", id, formatTime(exp)))
	}
	if rt := o.Retention; rt != nil && !archiving && now.Before(rt.until()) && !(rt.Mode == "Unlocked" && overrideUnlocked) {
		return forbidden(fmt.Sprintf("Object '%s' is subject to object retention and cannot be deleted or overwritten until %s", id, formatTime(rt.until())))
	}
	return nil
}

// validRetention checks a retention configuration sent with a write.
func validRetention(rt *objectRetention, now time.Time) error {
	if rt.Mode != "Unlocked" && rt.Mode != "Locked" {
		return badRequest("invalid", "Invalid retention mode. Use Unlocked or Locked.")
	}
	t, err := time.Parse(time.RFC3339Nano, rt.RetainUntilTime)
	if err != nil {
		return badRequest("invalid", "Invalid retainUntilTime. Use an RFC 3339 timestamp.")
	}
	if !t.After(now) {
		return badRequest("invalid", "The retainUntilTime must be in the future.")
	}
	if t.After(now.Add(maxRetentionSeconds * time.Second)) {
		return badRequest("invalid", "The retainUntilTime can be at most 100 years from now.")
	}
	return nil
}

// checkProtectionChange validates the holds and retention of an object write
// (create, or patch from prev) against its bucket. prev is nil for a new
// object.
func (r bucketRules) checkProtectionChange(prev *objectState, next objectState, now time.Time, overrideUnlocked bool) error {
	if next.Retention != nil {
		if !r.ObjectRetention {
			return badRequest("invalid", "This bucket doesn't have object retention enabled. Enable it when you create the bucket.")
		}
		if next.EventHold {
			return badRequest("invalid", "An object with an event-based hold can't have a retention configuration.")
		}
	}
	var old *objectRetention
	if prev != nil {
		old = prev.Retention
	}
	same := old != nil && next.Retention != nil && *old == *next.Retention
	if next.Retention != nil && !same {
		if err := validRetention(next.Retention, now); err != nil {
			return err
		}
	}
	if old == nil || same {
		return nil
	}
	switch {
	case old.Mode == "Locked" && next.Retention == nil:
		return forbidden("The object's retention is locked. It can't be removed.")
	case old.Mode == "Locked" && (next.Retention.Mode != "Locked" || next.Retention.until().Before(old.until())):
		return forbidden("The object's retention is locked. Its retain-until time can be extended, not reduced.")
	case old.Mode == "Unlocked" && !overrideUnlocked &&
		(next.Retention == nil || next.Retention.Mode == "Locked" || next.Retention.until().Before(old.until())):
		return forbidden("To remove or reduce unlocked retention, or to lock it, set overrideUnlockedRetention=true.")
	}
	return nil
}

// ---- Customer-supplied encryption keys ----

// setEncryption reads a customer-supplied key from the request's
// x-goog-encryption-* headers into a write.
func setEncryption(w *objectWrite, r *http.Request) error {
	key, err := parseCustomerKey(r.Header, "")
	if err != nil {
		return err
	}
	if key != nil {
		w.CustomerKeySHA256 = key.SHA256
		w.customerKey = key
	}
	return nil
}

// customerKey is a customer-supplied key as the x-goog-encryption-* headers
// give it. The raw key is held for the request and sealed for resumable sessions.
type customerKey struct {
	SHA256 string // base64
	Raw    []byte
}

// parseCustomerKey reads the encryption headers with prefix "" (the request's
// key) or "copy-source-". nil means the request has none.
func parseCustomerKey(h http.Header, prefix string) (*customerKey, error) {
	name := func(s string) string { return "X-Goog-" + prefix + "Encryption-" + s }
	algo, key, hash := h.Get(name("Algorithm")), h.Get(name("Key")), h.Get(name("Key-Sha256"))
	if algo == "" && key == "" && hash == "" {
		return nil, nil
	}
	if algo != "AES256" {
		return nil, badRequest("customerEncryptionAlgorithmIsInvalid", "Customer-supplied encryption needs x-goog-"+prefix+"encryption-algorithm: AES256.")
	}
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, badRequest("customerEncryptionKeyFormatIsInvalid", "The encryption key must be a base64-encoded 32-byte AES-256 key.")
	}
	sum := sha256.Sum256(raw)
	want := base64.StdEncoding.EncodeToString(sum[:])
	if hash != want {
		return nil, badRequest("customerEncryptionKeySha256IsInvalid", "Missing a SHA256 hash of the encryption key, or it is not Base64 encoded, or it does not match the encryption key.")
	}
	return &customerKey{SHA256: want, Raw: raw}, nil
}

// storedCustomerKeyHash is the hash of the key an object was written with, or "".
func storedCustomerKeyHash(extra map[string]json.RawMessage) string {
	var ce struct {
		KeySha256 string `json:"keySha256"`
	}
	json.Unmarshal(extra["customerEncryption"], &ce)
	return ce.KeySha256
}

// checkCustomerKey decides whether a read may proceed: an object written
// with a customer-supplied key needs that key, and one written without
// doesn't take one.
func checkCustomerKey(stored string, supplied *customerKey) error {
	switch {
	case stored != "" && supplied == nil:
		return badRequest("resourceIsEncryptedWithCustomerEncryptionKey", "The resource is encrypted with a customer-supplied encryption key, but the request did not provide one.")
	case stored != "" && supplied.SHA256 != stored:
		return badRequest("customerEncryptionKeyIsIncorrect", "The provided encryption key is incorrect.")
	case stored == "" && supplied != nil:
		return badRequest("invalid", "The object isn't encrypted with a customer-supplied key, but the request sent one.")
	}
	return nil
}

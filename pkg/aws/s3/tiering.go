package s3

import (
	"database/sql"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Intelligent-Tiering and archive restores.
//
// An object in INTELLIGENT_TIERING moves down the access tiers the longer it
// goes without a GET: Infrequent Access after 30 days, Archive Instant Access
// after 90, and, when the bucket's configuration opts in, Archive Access and
// Deep Archive Access after the days it names. A GET moves it back to Frequent
// Access. The tier is worked out from the last access and the service clock
// when a request needs it, so nothing has to run for an object to "move".
// Objects in the archive tiers, and in GLACIER and DEEP_ARCHIVE, refuse a GET
// with InvalidObjectState until RestoreObject finishes.

const (
	tierFrequent        = "FREQUENT_ACCESS"
	tierInfrequent      = "INFREQUENT_ACCESS"
	tierArchiveInstant  = "ARCHIVE_INSTANT_ACCESS"
	tierArchive         = "ARCHIVE_ACCESS"
	tierDeepArchive     = "DEEP_ARCHIVE_ACCESS"
	classIntelligent    = "INTELLIGENT_TIERING"
	day                 = 24 * time.Hour
	infrequentAfterDays = 30
	archiveInstantAfter = 90
)

// tieringRule is what a bucket's Intelligent-Tiering configuration opts an
// object into. Zero means the tier isn't enabled.
type tieringRule struct{ ArchiveDays, DeepArchiveDays int }

// tierFor is the access tier of an object that hasn't been read for idle.
func tierFor(idle time.Duration, rule tieringRule) string {
	days := int(idle / day)
	switch {
	case rule.DeepArchiveDays > 0 && days >= rule.DeepArchiveDays:
		return tierDeepArchive
	case rule.ArchiveDays > 0 && days >= rule.ArchiveDays:
		return tierArchive
	case days >= archiveInstantAfter:
		return tierArchiveInstant
	case days >= infrequentAfterDays:
		return tierInfrequent
	}
	return tierFrequent
}

// archiveInput is what decides whether an object's bytes can be read.
type archiveInput struct {
	Class    string
	Modified time.Time
	Accessed time.Time // zero: never read since it was written
	Ready    time.Time // when a requested restore finishes; zero: none requested
	Expiry   time.Time // when a restored copy goes away (GLACIER, DEEP_ARCHIVE)
	Rule     tieringRule
}

// archiveState is the readable state of an object at a time.
type archiveState struct {
	Tier          string // the Intelligent-Tiering access tier, if any
	Archived      bool   // a GET is refused
	ArchiveStatus string // x-amz-archive-status: ARCHIVE_ACCESS or DEEP_ARCHIVE_ACCESS
	Restore       string // x-amz-restore
}

func archiveStateOf(now time.Time, in archiveInput) archiveState {
	var st archiveState
	ongoing := !in.Ready.IsZero() && now.Before(in.Ready)
	if ongoing {
		st.Restore = `ongoing-request="true"`
	}
	switch in.Class {
	case classIntelligent:
		last := in.Accessed
		if last.IsZero() {
			last = in.Modified
		}
		if !in.Ready.IsZero() && !now.Before(in.Ready) && in.Ready.After(last) {
			last = in.Ready // a finished restore returns the object to Frequent Access
		}
		st.Tier = tierFor(now.Sub(last), in.Rule)
		if st.Tier == tierArchive || st.Tier == tierDeepArchive {
			st.Archived, st.ArchiveStatus = true, st.Tier
		}
	case "GLACIER", "DEEP_ARCHIVE":
		st.Archived = true
		if !ongoing && !in.Ready.IsZero() && now.Before(in.Expiry) {
			st.Archived = false
			st.Restore = fmt.Sprintf(`ongoing-request="false", expiry-date="%s"`, httpDate(in.Expiry))
		}
	}
	return st
}

// restoreDelay is how long a restore takes on the service clock.
func restoreDelay(class, tier, requested string) time.Duration {
	switch {
	case class == classIntelligent && tier == tierDeepArchive, class == "DEEP_ARCHIVE" && requested == "Bulk":
		return 48 * time.Hour
	case class == classIntelligent, class == "DEEP_ARCHIVE":
		return 12 * time.Hour
	case requested == "Expedited":
		return 5 * time.Minute
	case requested == "Bulk":
		return 12 * time.Hour
	}
	return 5 * time.Hour
}

func (c *tieringConfig) validate() error {
	if c.Status != "Enabled" && c.Status != "Disabled" {
		return malformedXML()
	}
	seen := map[string]bool{}
	for _, t := range c.Tierings {
		min := map[string]int{tierArchive: 90, tierDeepArchive: 180}[t.AccessTier]
		if min == 0 {
			return malformedXML()
		}
		if seen[t.AccessTier] {
			return invalidArgument("Tiering %s is listed twice.", t.AccessTier)
		}
		seen[t.AccessTier] = true
		if t.Days < min || t.Days > 730 {
			return invalidArgument("Days for %s must be between %d and 730.", t.AccessTier, min)
		}
	}
	return nil
}

func (c *tieringConfig) rule() tieringRule {
	var r tieringRule
	for _, t := range c.Tierings {
		if t.AccessTier == tierArchive {
			r.ArchiveDays = t.Days
		} else {
			r.DeepArchiveDays = t.Days
		}
	}
	return r
}

func (c *tieringConfig) matches(o *object) bool {
	if c.Status != "Enabled" {
		return false
	}
	if c.Filter == nil {
		return true
	}
	f := c.Filter.lifecycleFilter
	if c.Filter.And != nil {
		f = *c.Filter.And
	}
	return f.matches(o.Key, o.Tags, o.Size)
}

// tieringRuleFor finds the rule of the first enabled configuration whose
// filter matches the object.
func (s *Service) tieringRuleFor(rq *req, o *object) (tieringRule, error) {
	bodies, err := queryRows(rq.ctx, s.st.db, `SELECT body FROM s3_configs WHERE bucket = ? AND substr(kind, 1, ?) = ? ORDER BY kind`,
		func(rows *sql.Rows) ([]byte, error) {
			var b []byte
			err := rows.Scan(&b)
			return b, err
		}, o.Bucket, len(tieringConfigPrefix), tieringConfigPrefix)
	if err != nil {
		return tieringRule{}, err
	}
	for _, body := range bodies {
		var cfg tieringConfig
		if xml.Unmarshal(body, &cfg) == nil && cfg.matches(o) {
			return cfg.rule(), nil
		}
	}
	return tieringRule{}, nil
}

func (s *Service) archiveInputOf(rq *req, o *object) (archiveInput, error) {
	in := archiveInput{Class: o.StorageClass, Modified: o.Modified}
	var accessed, ready, expiry int64
	err := s.st.db.QueryRowContext(rq.ctx, `SELECT accessed, restore_ready, restore_expiry FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = ?`,
		o.Bucket, o.Key, o.VersionID).Scan(&accessed, &ready, &expiry)
	if err != nil {
		return in, err
	}
	fromMillis := func(ms int64) time.Time {
		if ms == 0 {
			return time.Time{}
		}
		return time.UnixMilli(ms).UTC()
	}
	in.Accessed, in.Ready, in.Expiry = fromMillis(accessed), fromMillis(ready), fromMillis(expiry)
	if o.StorageClass == classIntelligent {
		in.Rule, err = s.tieringRuleFor(rq, o)
	}
	return in, err
}

func invalidObjectState(class, tier, message string) *s3Error {
	e := s3Errorf(403, "InvalidObjectState", "%s", message)
	e.resource = map[string]string{"StorageClass": class}
	if tier != "" {
		e.resource["AccessTier"] = tier
	}
	return e
}

// archiveGate refuses to read an archived object, adds the archive headers to
// h (when it isn't nil), and, for a GET, marks an Intelligent-Tiering object
// as accessed so it returns to Frequent Access.
func (s *Service) archiveGate(rq *req, h http.Header, o *object, read bool) error {
	if o.StorageClass != classIntelligent && o.StorageClass != "GLACIER" && o.StorageClass != "DEEP_ARCHIVE" {
		return nil
	}
	in, err := s.archiveInputOf(rq, o)
	if err != nil {
		return err
	}
	now := s.now()
	st := archiveStateOf(now, in)
	if h != nil {
		if st.ArchiveStatus != "" {
			h.Set("x-amz-archive-status", st.ArchiveStatus)
		}
		if st.Restore != "" {
			h.Set("x-amz-restore", st.Restore)
		}
	}
	if st.Archived && read {
		return invalidObjectState(o.StorageClass, st.ArchiveStatus, "The operation is not valid for the object's storage class")
	}
	if read && h != nil && o.StorageClass == classIntelligent && rq.r.Method == http.MethodGet {
		_, err = s.st.db.ExecContext(rq.ctx, `UPDATE s3_objects SET accessed = ? WHERE bucket = ? AND key = ? AND version_id = ?`,
			now.UnixMilli(), o.Bucket, o.Key, o.VersionID)
	}
	return err
}

type restoreRequest struct {
	Days                 int    `xml:"Days"`
	Type                 string `xml:"Type"`
	Tier                 string `xml:"Tier"`
	GlacierJobParameters struct {
		Tier string `xml:"Tier"`
	} `xml:"GlacierJobParameters"`
}

func (s *Service) restoreObject(w http.ResponseWriter, rq *req) error {
	var in restoreRequest
	if data, err := io.ReadAll(io.LimitReader(bodyReader(rq.r), 1<<20)); err != nil {
		return err
	} else if len(strings.TrimSpace(string(data))) > 0 && xml.Unmarshal(data, &in) != nil {
		return malformedXML()
	}
	if in.Type == "SELECT" {
		return s3Errorf(501, "NotImplemented", "aws-local doesn't emulate S3 Select restores.")
	}
	tier := in.GlacierJobParameters.Tier
	if tier == "" {
		tier = in.Tier
	}
	if tier != "" && tier != "Expedited" && tier != "Standard" && tier != "Bulk" {
		return malformedXML()
	}
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := s.st.getObject(rq.ctx, tx, rq.bucket, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return err
	}
	notArchived := invalidObjectState(o.StorageClass, "", "Restore is not allowed for the object's current storage class")
	if o.StorageClass != classIntelligent && o.StorageClass != "GLACIER" && o.StorageClass != "DEEP_ARCHIVE" {
		return notArchived
	}
	input, err := s.archiveInputOf(rq, o)
	if err != nil {
		return err
	}
	now := s.now()
	st := archiveStateOf(now, input)
	status := 202
	var ready, expiry time.Time
	switch {
	case !input.Ready.IsZero() && now.Before(input.Ready):
		return s3Errorf(409, "RestoreAlreadyInProgress", "Object restore is already in progress")
	case o.StorageClass == classIntelligent:
		if !st.Archived {
			return notArchived
		}
		ready = now.Add(restoreDelay(o.StorageClass, st.Tier, tier))
	default:
		if in.Days < 1 {
			return malformedXML()
		}
		if !st.Archived && !input.Ready.IsZero() { // restored: extend the copy
			status, ready = 200, input.Ready
			expiry = now.Add(time.Duration(in.Days) * day)
			break
		}
		ready = now.Add(restoreDelay(o.StorageClass, "", tier))
		expiry = ready.Add(time.Duration(in.Days) * day)
	}
	var expiryMs int64
	if !expiry.IsZero() {
		expiryMs = expiry.UnixMilli()
	}
	if _, err := tx.ExecContext(rq.ctx, `UPDATE s3_objects SET restore_ready = ?, restore_expiry = ? WHERE bucket = ? AND key = ? AND version_id = ?`,
		ready.UnixMilli(), expiryMs, o.Bucket, o.Key, o.VersionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(status)
	return nil
}

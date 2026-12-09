package s3

import (
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type lifecycleConfiguration struct {
	Rules []lifecycleRule `xml:"Rule"`
}

type lifecycleFilter struct {
	Prefix  string
	Tags    []tag  `xml:"Tag"`
	Greater *int64 `xml:"ObjectSizeGreaterThan"`
	Less    *int64 `xml:"ObjectSizeLessThan"`
}

func (f lifecycleFilter) matches(key string, tags map[string]string, size int64) bool {
	if !strings.HasPrefix(key, f.Prefix) || (f.Greater != nil && size <= *f.Greater) || (f.Less != nil && size >= *f.Less) {
		return false
	}
	for _, tag := range f.Tags {
		if value, ok := tags[tag.Key]; !ok || value != tag.Value {
			return false
		}
	}
	return true
}

type lifecycleRule struct {
	ID     string
	Status string
	Prefix string
	Filter *struct {
		lifecycleFilter
		And *lifecycleFilter
	}
	Expiration struct {
		Days                      *int
		Date                      time.Time
		ExpiredObjectDeleteMarker bool
	}
	NoncurrentExpiration struct {
		Days *int `xml:"NoncurrentDays"`
		Keep int  `xml:"NewerNoncurrentVersions"`
	} `xml:"NoncurrentVersionExpiration"`
	Transitions           []lifecycleTransition `xml:"Transition"`
	NoncurrentTransitions []lifecycleTransition `xml:"NoncurrentVersionTransition"`
	Abort                 struct {
		Days *int `xml:"DaysAfterInitiation"`
	} `xml:"AbortIncompleteMultipartUpload"`
}

type lifecycleTransition struct {
	Days                    *int
	Date                    time.Time
	NoncurrentDays          *int
	NewerNoncurrentVersions int
	StorageClass            string
}

func (r lifecycleRule) filter() lifecycleFilter {
	if r.Filter == nil {
		return lifecycleFilter{Prefix: r.Prefix}
	}
	if r.Filter.And != nil {
		return *r.Filter.And
	}
	return r.Filter.lifecycleFilter
}

func lifecycleDue(start time.Time, days *int, date time.Time) time.Time {
	if days == nil {
		return date.UTC()
	}
	if start.IsZero() {
		return time.Time{}
	}
	return start.UTC().Truncate(24*time.Hour).AddDate(0, 0, *days+1)
}

func due(now, date time.Time) bool {
	return !date.IsZero() && !now.Before(date)
}

func (cfg lifecycleConfiguration) expiration(o *object) (time.Time, string) {
	var earliest time.Time
	var id string
	for _, rule := range cfg.Rules {
		if rule.Status != "Enabled" || !rule.filter().matches(o.Key, o.Tags, o.Size) {
			continue
		}
		date := lifecycleDue(o.Modified, rule.Expiration.Days, rule.Expiration.Date)
		if !date.IsZero() && (earliest.IsZero() || date.Before(earliest)) {
			earliest, id = date, rule.ID
		}
	}
	return earliest, id
}

func (s *Service) expirationHeader(h http.Header, rq *req, o *object) {
	if !o.Latest {
		return
	}
	body, ok, err := s.st.config(rq.ctx, s.st.db, rq.bucket, "lifecycle")
	var cfg lifecycleConfiguration
	if err != nil || !ok || xml.Unmarshal(body, &cfg) != nil {
		return
	}
	if expiry, id := cfg.expiration(o); !expiry.IsZero() {
		h.Set("x-amz-expiration", fmt.Sprintf(`expiry-date="%s", rule-id="%s"`, httpDate(expiry), strings.ReplaceAll(url.QueryEscape(id), "+", "%20")))
	}
}

func (s *Service) putLifecycle(w http.ResponseWriter, rq *req, body []byte) error {
	var cfg lifecycleConfiguration
	if err := xml.Unmarshal(body, &cfg); err != nil || len(cfg.Rules) == 0 {
		return malformedXML()
	}
	size := rq.r.Header.Get(minSizeHeader)
	if size == "" {
		size = "all_storage_classes_128K"
	}
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !bucketExists(rq, tx) {
		return noSuchBucket(rq.bucket)
	}
	if err := s.st.setConfig(rq.ctx, tx, rq.bucket, "lifecycle", body); err != nil {
		return err
	}
	if err := s.st.setConfig(rq.ctx, tx, rq.bucket, "lifecycle-min-size", []byte(size)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.Header().Set(minSizeHeader, size)
	w.WriteHeader(200)
	return nil
}

func (s *Service) Tick(ctx context.Context) {
	s.tickAdvanced(ctx)
	names, err := queryRows(ctx, s.st.db, `SELECT bucket FROM s3_configs WHERE kind = 'lifecycle'`, func(rows *sql.Rows) (string, error) {
		var name string
		err := rows.Scan(&name)
		return name, err
	})
	if err != nil {
		log.Printf("s3: listing lifecycle configurations: %v", err)
		return
	}
	now := s.now()
	for _, name := range names {
		if err := s.runLifecycle(ctx, name, now); err != nil {
			log.Printf("s3: applying lifecycle to %s: %v", name, err)
		}
	}
}

type lifecycleVersion struct {
	*object
	noncurrentSince time.Time
}

func (s *Service) runLifecycle(ctx context.Context, name string, now time.Time) error {
	tx, err := s.st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	body, ok, err := s.st.config(ctx, tx, name, "lifecycle")
	if err != nil || !ok {
		return err
	}
	var cfg lifecycleConfiguration
	if err := xml.Unmarshal(body, &cfg); err != nil {
		return err
	}
	b, err := s.st.bucket(ctx, tx, name)
	if err != nil {
		return err
	}
	minSize, _, err := s.st.config(ctx, tx, name, "lifecycle-min-size")
	if err != nil {
		return err
	}
	versions, err := queryRows(ctx, tx, `SELECT `+objectColumns+`, noncurrent_since FROM s3_objects WHERE bucket = ? ORDER BY key, seq DESC`, func(rows *sql.Rows) (lifecycleVersion, error) {
		var since sql.NullInt64
		o, err := scanObject(func(args ...any) error { return rows.Scan(append(args, &since)...) })
		v := lifecycleVersion{object: o}
		if since.Valid {
			v.noncurrentSince = time.UnixMilli(since.Int64)
		}
		return v, err
	}, name)
	if err != nil {
		return err
	}
	type notification struct {
		event  string
		object *object
	}
	var notes []notification
	var blobs []string
	for start := 0; start < len(versions); {
		end := start + 1
		for end < len(versions) && versions[end].Key == versions[start].Key {
			end++
		}
		newer := 0
		for i := start; i < end; i++ {
			v := versions[i]
			event, class := cfg.action(v, end-start, newer, now, string(minSize))
			if !v.Latest && !v.DeleteMarker {
				newer++
			}
			switch event {
			case "LifecycleExpiration:Delete":
				if v.Latest && !v.DeleteMarker && b.Versioning != "" {
					m := &object{Key: v.Key, DeleteMarker: true, Modified: now}
					old, err := s.st.putVersion(ctx, tx, b, m)
					if err != nil {
						return err
					}
					blobs = append(blobs, old...)
					notes = append(notes, notification{"LifecycleExpiration:DeleteMarkerCreated", m})
					continue
				}
				blob, _, err := s.st.deleteVersion(ctx, tx, name, v.Key, v.VersionID)
				if err != nil {
					return err
				}
				blobs = append(blobs, blob)
			case "LifecycleTransition":
				if _, err := tx.ExecContext(ctx, `UPDATE s3_objects SET storage_class = ? WHERE bucket = ? AND key = ? AND version_id = ?`, class, name, v.Key, v.VersionID); err != nil {
					return err
				}
				v.StorageClass = class
			}
			if event != "" {
				notes = append(notes, notification{event, v.object})
			}
		}
		start = end
	}
	aborted, err := s.abortLifecycleUploads(ctx, tx, name, cfg, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.st.removeBlobs(append(blobs, aborted...)...)
	rq := &req{ctx: ctx, bucket: name, caller: protocol.Caller{Arn: "s3.amazonaws.com"}}
	for _, n := range notes {
		s.notify(rq, b, n.event, n.object)
	}
	return nil
}

func (cfg lifecycleConfiguration) action(v lifecycleVersion, versions, newer int, now time.Time, minSize string) (event, class string) {
	if v.Latest && !v.DeleteMarker {
		date, _ := cfg.expiration(v.object)
		if due(now, date) {
			return "LifecycleExpiration:Delete", ""
		}
	}
	rank := lifecycleClassRank(v.StorageClass)
	for _, rule := range cfg.Rules {
		f := rule.filter()
		if rule.Status != "Enabled" || !f.matches(v.Key, v.Tags, v.Size) {
			continue
		}
		if v.DeleteMarker {
			if v.Latest && versions == 1 && (rule.Expiration.ExpiredObjectDeleteMarker || due(now, lifecycleDue(v.Modified, rule.Expiration.Days, rule.Expiration.Date))) {
				return "LifecycleExpiration:Delete", ""
			}
			continue
		}
		transitions := rule.Transitions
		if !v.Latest {
			e := rule.NoncurrentExpiration
			if newer >= e.Keep && due(now, lifecycleDue(v.noncurrentSince, e.Days, time.Time{})) && !lifecycleRetained(v.object, now) {
				return "LifecycleExpiration:Delete", ""
			}
			transitions = rule.NoncurrentTransitions
		}
		for _, tr := range transitions {
			date := lifecycleDue(v.Modified, tr.Days, tr.Date)
			if !v.Latest {
				if newer < tr.NewerNoncurrentVersions {
					continue
				}
				date = lifecycleDue(v.noncurrentSince, tr.NoncurrentDays, time.Time{})
			}
			if f.Greater == nil && f.Less == nil && v.Size < 128*1024 &&
				!(minSize == "varies_by_storage_class" && (tr.StorageClass == "GLACIER" || tr.StorageClass == "DEEP_ARCHIVE")) {
				continue
			}
			if next := lifecycleClassRank(tr.StorageClass); next > rank && canLifecycleTransition(v.StorageClass, tr.StorageClass) && due(now, date) {
				class, rank = tr.StorageClass, next
			}
		}
	}
	if class != "" {
		return "LifecycleTransition", class
	}
	return "", ""
}

func lifecycleRetained(o *object, now time.Time) bool {
	if o.Meta["X-Amz-Object-Lock-Legal-Hold"] == "ON" {
		return true
	}
	retainUntil, err := time.Parse(time.RFC3339, o.Meta["X-Amz-Object-Lock-Retain-Until-Date"])
	return err == nil && now.Before(retainUntil)
}

func lifecycleClassRank(class string) int {
	switch class {
	case "STANDARD_IA":
		return 1
	case "INTELLIGENT_TIERING":
		return 2
	case "ONEZONE_IA":
		return 3
	case "GLACIER_IR":
		return 4
	case "GLACIER":
		return 5
	case "DEEP_ARCHIVE":
		return 6
	default:
		return 0
	}
}

func canLifecycleTransition(from, to string) bool {
	switch from {
	case "", "STANDARD", "STANDARD_IA", "INTELLIGENT_TIERING":
		return true
	case "ONEZONE_IA", "GLACIER_IR":
		return to == "GLACIER" || to == "DEEP_ARCHIVE"
	case "GLACIER":
		return to == "DEEP_ARCHIVE"
	default:
		return false
	}
}

func (s *Service) abortLifecycleUploads(ctx context.Context, tx *sql.Tx, bucket string, cfg lifecycleConfiguration, now time.Time) ([]string, error) {
	type initiatedUpload struct {
		id, key string
		at      int64
	}
	uploads, err := queryRows(ctx, tx, `SELECT upload_id,key,initiated FROM s3_uploads WHERE bucket = ?`, func(rows *sql.Rows) (initiatedUpload, error) {
		var u initiatedUpload
		err := rows.Scan(&u.id, &u.key, &u.at)
		return u, err
	}, bucket)
	if err != nil {
		return nil, err
	}
	var blobs []string
	for _, u := range uploads {
		for _, rule := range cfg.Rules {
			if rule.Status != "Enabled" || !rule.filter().matches(u.key, nil, 0) || !due(now, lifecycleDue(time.UnixMilli(u.at), rule.Abort.Days, time.Time{})) {
				continue
			}
			removed, err := s.st.abortUpload(ctx, tx, u.id)
			if err != nil {
				return nil, err
			}
			blobs = append(blobs, removed...)
			break
		}
	}
	return blobs, nil
}

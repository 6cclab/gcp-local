package s3

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// afterAll is greater than any key that starts with a given prefix: 0xFF
// never appears in UTF-8, and SQLite compares keys byte by byte, as S3
// orders them.
const afterAll = "\xff\xff\xff\xff"

// listEntry is one key or common prefix in a listing.
type listEntry struct {
	obj    *object
	prefix string // set for a common prefix
}

// listing walks a bucket's keys in order from after `after`, under prefix,
// folding keys that contain delimiter after the prefix into common
// prefixes, until max entries. versions lists every version and delete
// marker rather than only latest objects. It returns the entries and
// whether more are left.
func (s *Service) listing(ctx context.Context, bucketName, prefix, delimiter, after, afterVersion string, max int, versions bool) ([]listEntry, bool, error) {
	var out []listEntry
	cursor := after
	cursorVersionSeq := int64(-1)
	if versions && afterVersion != "" && after != "" {
		var seq int64
		if err := s.st.db.QueryRowContext(ctx, `SELECT seq FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = ?`, bucketName, after, afterVersion).Scan(&seq); err == nil {
			cursorVersionSeq = seq
		}
	}
	upper := prefix + afterAll
	for {
		var rows *sql.Rows
		var err error
		switch {
		case versions && cursorVersionSeq >= 0:
			// The rest of the cursor key's versions (newest first), then later keys.
			rows, err = s.st.db.QueryContext(ctx, `SELECT `+objectColumns+` FROM s3_objects WHERE bucket = ?
				AND ((key = ? AND seq < ?) OR key > ?) AND key >= ? AND key < ? ORDER BY key, seq DESC LIMIT 1000`,
				bucketName, cursor, cursorVersionSeq, cursor, prefix, upper)
		case versions:
			rows, err = s.st.db.QueryContext(ctx, `SELECT `+objectColumns+` FROM s3_objects WHERE bucket = ?
				AND key > ? AND key >= ? AND key < ? ORDER BY key, seq DESC LIMIT 1000`, bucketName, cursor, prefix, upper)
		default:
			rows, err = s.st.db.QueryContext(ctx, `SELECT `+objectColumns+` FROM s3_objects WHERE bucket = ? AND latest = 1 AND delete_marker = 0
				AND key > ? AND key >= ? AND key < ? ORDER BY key LIMIT 1000`, bucketName, cursor, prefix, upper)
		}
		if err != nil {
			return nil, false, err
		}
		var batch []*object
		for rows.Next() {
			o, err := scanObject(rows.Scan)
			if err != nil {
				rows.Close()
				return nil, false, err
			}
			batch = append(batch, o)
		}
		rows.Close()
		if len(batch) == 0 {
			return out, false, nil
		}
		skipped := false
		for _, o := range batch {
			if delimiter != "" {
				rest := o.Key[len(prefix):]
				if i := strings.Index(rest, delimiter); i >= 0 {
					cp := prefix + rest[:i+len(delimiter)]
					if len(out) == max {
						return out, true, nil
					}
					out = append(out, listEntry{prefix: cp})
					// Skip every other key under this common prefix.
					cursor, cursorVersionSeq, skipped = cp+afterAll, -1, true
					break
				}
			}
			if len(out) == max {
				return out, true, nil
			}
			out = append(out, listEntry{obj: o})
			cursor = o.Key
			if versions {
				var seq int64
				s.st.db.QueryRowContext(ctx, `SELECT seq FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = ?`, bucketName, o.Key, o.VersionID).Scan(&seq)
				cursorVersionSeq = seq
			}
		}
		if !skipped && len(batch) < 1000 {
			return out, false, nil
		}
	}
}

func maxKeys(q url.Values) (int, error) {
	v := q.Get("max-keys")
	if v == "" {
		return 1000, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, invalidArgument("max-keys must be a whole number from 0 to 1000.")
	}
	return min(n, 1000), nil
}

// encodeKey applies encoding-type=url, which the AWS CLI asks for.
func encodeKey(k string, enc bool) string {
	if !enc {
		return k
	}
	return strings.ReplaceAll(url.QueryEscape(k), "+", "%20")
}

type contents struct {
	Key               string `xml:"Key" json:"Key"`
	LastModified      string `xml:"LastModified" json:"LastModified"`
	ETag              string `xml:"ETag" json:"ETag"`
	ChecksumAlgorithm string `xml:"ChecksumAlgorithm,omitempty" json:"ChecksumAlgorithm,omitempty"`
	ChecksumType      string `xml:"ChecksumType,omitempty" json:"ChecksumType,omitempty"`
	Size              int64  `xml:"Size" json:"Size"`
	StorageClass      string `xml:"StorageClass" json:"StorageClass"`
	Owner             *owner `xml:"Owner,omitempty" json:"Owner,omitempty"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix" json:"Prefix"`
}

type listV2Result struct {
	XMLName               xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult" json:"-"`
	Name                  string         `xml:"Name" json:"Name"`
	Prefix                string         `xml:"Prefix" json:"Prefix"`
	Delimiter             string         `xml:"Delimiter,omitempty" json:"Delimiter,omitempty"`
	MaxKeys               int            `xml:"MaxKeys" json:"MaxKeys"`
	EncodingType          string         `xml:"EncodingType,omitempty" json:"EncodingType,omitempty"`
	KeyCount              int            `xml:"KeyCount" json:"KeyCount"`
	IsTruncated           bool           `xml:"IsTruncated" json:"IsTruncated"`
	ContinuationToken     string         `xml:"ContinuationToken,omitempty" json:"ContinuationToken,omitempty"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty" json:"NextContinuationToken,omitempty"`
	StartAfter            string         `xml:"StartAfter,omitempty" json:"StartAfter,omitempty"`
	Contents              []contents     `xml:"Contents" json:"Contents,omitempty"`
	CommonPrefixes        []commonPrefix `xml:"CommonPrefixes" json:"CommonPrefixes,omitempty"`
}

func toContents(o *object, account string, withOwner, enc bool) contents {
	c := contents{Key: encodeKey(o.Key, enc), LastModified: iso(o.Modified), ETag: o.ETag, Size: o.Size, StorageClass: o.StorageClass}
	if o.ChecksumAlg != "" {
		c.ChecksumAlgorithm, c.ChecksumType = o.ChecksumAlg, o.ChecksumType
	}
	if withOwner {
		ow := ownerOf(account)
		c.Owner = &ow
	}
	return c
}

func (s *Service) listV2(rq *req) (*listV2Result, error) {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return nil, err
	}
	q := rq.q
	max, err := maxKeys(q)
	if err != nil {
		return nil, err
	}
	enc := q.Get("encoding-type") == "url"
	after := q.Get("start-after")
	if tok := q.Get("continuation-token"); tok != "" {
		k, err := base64.RawURLEncoding.DecodeString(tok)
		if err != nil {
			return nil, invalidArgument("The continuation token provided is incorrect")
		}
		after = string(k)
	}
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	entries, more, err := s.listing(rq.ctx, b.Name, prefix, delim, after, "", max, false)
	if err != nil {
		return nil, err
	}
	out := &listV2Result{Name: b.Name, Prefix: encodeKey(prefix, enc), Delimiter: encodeKey(delim, enc), MaxKeys: max,
		KeyCount: len(entries), IsTruncated: more, ContinuationToken: q.Get("continuation-token"), StartAfter: encodeKey(q.Get("start-after"), enc)}
	if enc {
		out.EncodingType = "url"
	}
	owner := q.Get("fetch-owner") == "true"
	last := ""
	for _, e := range entries {
		if e.obj != nil {
			out.Contents = append(out.Contents, toContents(e.obj, b.Account, owner, enc))
			last = e.obj.Key
		} else {
			out.CommonPrefixes = append(out.CommonPrefixes, commonPrefix{encodeKey(e.prefix, enc)})
			last = e.prefix + afterAll
		}
	}
	if more {
		out.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(last))
	}
	return out, nil
}

func (s *Service) listObjectsV2(w http.ResponseWriter, rq *req) error {
	out, err := s.listV2(rq)
	if err != nil {
		return err
	}
	writeXML(w, 200, out)
	return nil
}

type listV1Result struct {
	XMLName        xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name           string         `xml:"Name"`
	Prefix         string         `xml:"Prefix"`
	Marker         string         `xml:"Marker"`
	NextMarker     string         `xml:"NextMarker,omitempty"`
	Delimiter      string         `xml:"Delimiter,omitempty"`
	MaxKeys        int            `xml:"MaxKeys"`
	EncodingType   string         `xml:"EncodingType,omitempty"`
	IsTruncated    bool           `xml:"IsTruncated"`
	Contents       []contents     `xml:"Contents"`
	CommonPrefixes []commonPrefix `xml:"CommonPrefixes"`
}

func (s *Service) listObjects(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	q := rq.q
	max, err := maxKeys(q)
	if err != nil {
		return err
	}
	enc := q.Get("encoding-type") == "url"
	prefix, delim, marker := q.Get("prefix"), q.Get("delimiter"), q.Get("marker")
	entries, more, err := s.listing(rq.ctx, b.Name, prefix, delim, marker, "", max, false)
	if err != nil {
		return err
	}
	out := listV1Result{Name: b.Name, Prefix: encodeKey(prefix, enc), Marker: encodeKey(marker, enc), Delimiter: encodeKey(delim, enc), MaxKeys: max, IsTruncated: more}
	if enc {
		out.EncodingType = "url"
	}
	last := ""
	for _, e := range entries {
		if e.obj != nil {
			out.Contents = append(out.Contents, toContents(e.obj, b.Account, true, enc))
			last = e.obj.Key
		} else {
			out.CommonPrefixes = append(out.CommonPrefixes, commonPrefix{encodeKey(e.prefix, enc)})
			last = e.prefix
		}
	}
	if more && delim != "" {
		out.NextMarker = encodeKey(last, enc)
	}
	writeXML(w, 200, out)
	return nil
}

type versionEntry struct {
	XMLName      xml.Name
	Key          string `xml:"Key"`
	VersionId    string `xml:"VersionId"`
	IsLatest     bool   `xml:"IsLatest"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag,omitempty"`
	Size         *int64 `xml:"Size,omitempty"`
	StorageClass string `xml:"StorageClass,omitempty"`
	Owner        owner  `xml:"Owner"`
}

type listVersionsResult struct {
	XMLName             xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListVersionsResult"`
	Name                string         `xml:"Name"`
	Prefix              string         `xml:"Prefix"`
	KeyMarker           string         `xml:"KeyMarker"`
	VersionIdMarker     string         `xml:"VersionIdMarker"`
	NextKeyMarker       string         `xml:"NextKeyMarker,omitempty"`
	NextVersionIdMarker string         `xml:"NextVersionIdMarker,omitempty"`
	Delimiter           string         `xml:"Delimiter,omitempty"`
	MaxKeys             int            `xml:"MaxKeys"`
	EncodingType        string         `xml:"EncodingType,omitempty"`
	IsTruncated         bool           `xml:"IsTruncated"`
	Entries             []versionEntry `xml:",any"`
	CommonPrefixes      []commonPrefix `xml:"CommonPrefixes"`
}

func (s *Service) listObjectVersions(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	q := rq.q
	max, err := maxKeys(q)
	if err != nil {
		return err
	}
	enc := q.Get("encoding-type") == "url"
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	entries, more, err := s.listing(rq.ctx, b.Name, prefix, delim, q.Get("key-marker"), q.Get("version-id-marker"), max, true)
	if err != nil {
		return err
	}
	out := listVersionsResult{Name: b.Name, Prefix: encodeKey(prefix, enc), KeyMarker: encodeKey(q.Get("key-marker"), enc),
		VersionIdMarker: q.Get("version-id-marker"), Delimiter: encodeKey(delim, enc), MaxKeys: max, IsTruncated: more}
	if enc {
		out.EncodingType = "url"
	}
	ow := ownerOf(b.Account)
	for _, e := range entries {
		if e.obj == nil {
			out.CommonPrefixes = append(out.CommonPrefixes, commonPrefix{encodeKey(e.prefix, enc)})
			out.NextKeyMarker, out.NextVersionIdMarker = encodeKey(e.prefix, enc), ""
			continue
		}
		o := e.obj
		v := versionEntry{Key: encodeKey(o.Key, enc), VersionId: o.VersionID, IsLatest: o.Latest, LastModified: iso(o.Modified), Owner: ow}
		if o.DeleteMarker {
			v.XMLName.Local = "DeleteMarker"
		} else {
			v.XMLName.Local = "Version"
			v.ETag, v.StorageClass = o.ETag, o.StorageClass
			size := o.Size
			v.Size = &size
		}
		out.Entries = append(out.Entries, v)
		out.NextKeyMarker, out.NextVersionIdMarker = encodeKey(o.Key, enc), o.VersionID
	}
	if !more {
		out.NextKeyMarker, out.NextVersionIdMarker = "", ""
	}
	writeXML(w, 200, out)
	return nil
}

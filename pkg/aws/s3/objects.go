package s3

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// storedHeaders are the request headers kept with an object and sent back
// on GET and HEAD, besides Content-Type, Content-Encoding and x-amz-meta-*.
var storedHeaders = []string{
	"Content-Disposition", "Content-Language", "Cache-Control", "Expires",
	"X-Amz-Website-Redirect-Location", "X-Amz-Server-Side-Encryption",
	"X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", "X-Amz-Server-Side-Encryption-Bucket-Key-Enabled",
	"X-Amz-Object-Lock-Mode", "X-Amz-Object-Lock-Retain-Until-Date", "X-Amz-Object-Lock-Legal-Hold",
}

// objectMeta is what a PUT stores about an object, from its headers.
func objectMeta(r *http.Request) map[string]string {
	m := map[string]string{}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "binary/octet-stream"
	}
	m["Content-Type"] = ct
	if ce := contentEncoding(r); ce != "" {
		m["Content-Encoding"] = ce
	}
	for _, h := range storedHeaders {
		if v := r.Header.Get(h); v != "" {
			m[h] = v
		}
	}
	for k, v := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") && len(v) > 0 {
			m[strings.ToLower(k)] = v[0]
		}
	}
	return m
}

// parseTagging reads tags in the x-amz-tagging header's form: a URL query.
func parseTagging(s string) (map[string]string, error) {
	tags := map[string]string{}
	if s == "" {
		return tags, nil
	}
	v, err := url.ParseQuery(s)
	if err != nil {
		return nil, invalidArgument("x-amz-tagging isn't a valid query string.")
	}
	for k := range v {
		tags[k] = v.Get(k)
	}
	return tags, checkTags(tags)
}

func checkTags(tags map[string]string) error {
	if len(tags) > 10 {
		return s3Errorf(400, "BadRequest", "Object tags cannot be greater than 10")
	}
	for k, v := range tags {
		if k == "" || len(k) > 128 || len(v) > 256 {
			return s3Errorf(400, "InvalidTag", "The TagKey you have provided is invalid")
		}
	}
	return nil
}

// checkConditionalWrite applies If-None-Match: * and If-Match on a write.
func (s *Service) checkConditionalWrite(rq *req, q querier) error {
	inm, im := rq.r.Header.Get("If-None-Match"), rq.r.Header.Get("If-Match")
	if inm == "" && im == "" {
		return nil
	}
	cur, err := s.st.getObject(rq.ctx, q, rq.bucket, rq.key, "")
	exists := err == nil
	if inm == "*" && exists {
		return preconditionFailed("If-None-Match")
	}
	if im != "" && (!exists || !etagMatches(im, cur.ETag)) {
		if !exists {
			return noSuchKey(rq.key)
		}
		return preconditionFailed("If-Match")
	}
	return nil
}

func preconditionFailed(cond string) *s3Error {
	e := s3Errorf(412, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	e.resource = map[string]string{"Condition": cond}
	return e
}

func etagMatches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" || strings.Trim(t, `"`) == strings.Trim(etag, `"`) {
			return true
		}
	}
	return false
}

// saveBody writes a request body to a blob and checks the digests the
// request gave: Content-MD5 and an x-amz-checksum-* header or trailer.
func (s *Service) saveBody(r *http.Request, rd io.Reader, trailers func() map[string]string) (written, string, error) {
	alg, want := requestedChecksum(r)
	if alg == "" {
		alg = defaultChecksum
	}
	wr, err := s.st.writeBlob(rd, alg)
	if err != nil {
		return written{}, "", err
	}
	if want == "" && alg != "" {
		want = trailers()[checksumHeader(alg)]
	}
	if want != "" && want != wr.checksum {
		s.st.removeBlobs(wr.blob)
		return written{}, "", s3Errorf(400, "BadDigest", "The %s you specified did not match the calculated checksum.", strings.ToUpper(alg))
	}
	if md := r.Header.Get("Content-Md5"); md != "" {
		if base64.StdEncoding.EncodeToString(wr.md5) != md {
			s.st.removeBlobs(wr.blob)
			return written{}, "", s3Errorf(400, "BadDigest", "The Content-MD5 you specified did not match what we received.")
		}
	}
	if dl := r.Header.Get("X-Amz-Decoded-Content-Length"); dl != "" {
		if n, err := strconv.ParseInt(dl, 10, 64); err == nil && n != wr.size {
			s.st.removeBlobs(wr.blob)
			return written{}, "", s3Errorf(400, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header.")
		}
	}
	return wr, alg, nil
}

func (s *Service) putObject(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	meta := objectMeta(rq.r)
	if err := s.newObjectACL(rq, b, meta); err != nil {
		return err
	}
	if len(rq.key) > 1024 {
		return s3Errorf(400, "KeyTooLongError", "Your key is too long")
	}
	tags, err := parseTagging(rq.r.Header.Get("X-Amz-Tagging"))
	if err != nil {
		return err
	}
	if err := s.checkConditionalWrite(rq, s.st.db); err != nil {
		return err
	}
	rd, trailers := body(rq.r)
	wr, alg, err := s.saveBody(rq.r, rd, trailers)
	if err != nil {
		return err
	}
	o := &object{Key: rq.key, Size: wr.size, ETag: etagOf(wr.md5), Modified: s.now(), Blob: wr.blob, Meta: meta,
		Tags: tags, StorageClass: storageClass(rq.r), ChecksumAlg: alg, Checksum: wr.checksum}
	if alg != "" {
		o.ChecksumType = "FULL_OBJECT"
	}
	if err := s.commitVersion(rq, b, o); err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	writeVersionHeaders(w, b, o)
	w.Header().Set("ETag", o.ETag)
	if alg != "" {
		w.Header().Set(checksumHeader(alg), o.Checksum)
		w.Header().Set("x-amz-checksum-type", o.ChecksumType)
	}
	w.Header().Set("x-amz-server-side-encryption", sse(o))
	w.WriteHeader(200)
	s.notify(rq, b, "ObjectCreated:Put", o)
	return nil
}

func storageClass(r *http.Request) string {
	if c := r.Header.Get("X-Amz-Storage-Class"); c != "" {
		return c
	}
	return "STANDARD"
}

func sse(o *object) string {
	if v := o.Meta["X-Amz-Server-Side-Encryption"]; v != "" {
		return v
	}
	return "AES256" // every object is encrypted with SSE-S3 by default, and S3 says so
}

// commitVersion stores o as the key's latest version in one transaction,
// then removes the blob of the null version it replaced, if any.
func (s *Service) commitVersion(rq *req, b *bucket, o *object) error {
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !bucketExists(rq, tx) {
		return noSuchBucket(rq.bucket)
	}
	old, err := s.st.putVersion(rq.ctx, tx, b, o)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.st.removeBlobs(old...)
	return nil
}

func writeVersionHeaders(w http.ResponseWriter, b *bucket, o *object) {
	if b.Versioning != "" || o.VersionID != "null" {
		w.Header().Set("x-amz-version-id", o.VersionID)
	}
}

// byteRange is a parsed Range header: a single range, as S3 serves.
type byteRange struct{ start, end int64 } // inclusive

// parseRange reads "bytes=a-b", "bytes=a-" or "bytes=-n" against an object
// of size bytes. ok is false when the header isn't a single byte range
// (S3 then sends the whole object); satisfiable is false when the range
// starts past the end.
func parseRange(h string, size int64) (r byteRange, ok, satisfiable bool) {
	spec, found := strings.CutPrefix(strings.TrimSpace(h), "bytes=")
	if !found || strings.Contains(spec, ",") {
		return byteRange{}, false, false
	}
	a, b, found := strings.Cut(spec, "-")
	if !found {
		return byteRange{}, false, false
	}
	switch {
	case a == "":
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return byteRange{}, false, false
		}
		if size == 0 {
			return byteRange{}, true, false
		}
		return byteRange{max(size-n, 0), size - 1}, true, true
	default:
		start, err := strconv.ParseInt(a, 10, 64)
		if err != nil {
			return byteRange{}, false, false
		}
		end := size - 1
		if b != "" {
			if end, err = strconv.ParseInt(b, 10, 64); err != nil || end < start {
				return byteRange{}, false, false
			}
			end = min(end, size-1)
		}
		if start >= size {
			return byteRange{}, true, false
		}
		return byteRange{start, end}, true, true
	}
}

// readConditions applies a GET's If-* headers: 412 for If-Match and
// If-Unmodified-Since, 304 for If-None-Match and If-Modified-Since.
func readConditions(r *http.Request, o *object) (status int, cond string) {
	mod := o.Modified.Truncate(time.Second)
	if im := r.Header.Get("If-Match"); im != "" {
		if !etagMatches(im, o.ETag) {
			return 412, "If-Match"
		}
	} else if ius := r.Header.Get("If-Unmodified-Since"); ius != "" {
		if t, err := http.ParseTime(ius); err == nil && mod.After(t) {
			return 412, "If-Unmodified-Since"
		}
	}
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		if etagMatches(inm, o.ETag) {
			return 304, ""
		}
	} else if ims := r.Header.Get("If-Modified-Since"); ims != "" {
		if t, err := http.ParseTime(ims); err == nil && !mod.After(t) {
			return 304, ""
		}
	}
	return 0, ""
}

var responseOverrides = map[string]string{
	"response-content-type":        "Content-Type",
	"response-content-language":    "Content-Language",
	"response-expires":             "Expires",
	"response-cache-control":       "Cache-Control",
	"response-content-disposition": "Content-Disposition",
	"response-content-encoding":    "Content-Encoding",
}

func (s *Service) getObject(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	o, err := s.st.getObject(rq.ctx, s.st.db, rq.bucket, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return err
	}
	h := w.Header()
	writeObjectHeaders(h, b, o)
	s.expirationHeader(h, rq, o)
	if err := s.archiveGate(rq, h, o, rq.r.Method == http.MethodGet); err != nil {
		return err
	}
	if status, cond := readConditions(rq.r, o); status == 412 {
		return preconditionFailed(cond)
	} else if status == 304 {
		w.WriteHeader(304)
		return nil
	}
	for q, header := range responseOverrides {
		if v := rq.q.Get(q); v != "" {
			h.Set(header, v)
		}
	}
	rng, ranged, ok := parseRange(rq.r.Header.Get("Range"), o.Size)
	if ranged && !ok {
		e := s3Errorf(416, "InvalidRange", "The requested range is not satisfiable")
		e.headers = map[string]string{"Content-Range": fmt.Sprintf("bytes */%d", o.Size)}
		return e
	}
	full := !ranged
	if full && o.ChecksumAlg != "" && strings.EqualFold(rq.r.Header.Get("X-Amz-Checksum-Mode"), "ENABLED") {
		h.Set(checksumHeader(o.ChecksumAlg), o.Checksum)
		h.Set("x-amz-checksum-type", o.ChecksumType)
	}
	if !full {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, o.Size))
		h.Set("Content-Length", strconv.FormatInt(rng.end-rng.start+1, 10))
	} else {
		h.Set("Content-Length", strconv.FormatInt(o.Size, 10))
	}
	status := 200
	if !full {
		status = 206
	}
	if rq.r.Method == http.MethodHead {
		w.WriteHeader(status)
		return nil
	}
	f, err := os.Open(s.st.blobPath(o.Blob))
	if err != nil {
		return err
	}
	defer f.Close()
	w.WriteHeader(status)
	if full {
		io.Copy(w, f)
	} else {
		io.Copy(w, io.NewSectionReader(f, rng.start, rng.end-rng.start+1))
	}
	return nil
}

func writeObjectHeaders(h http.Header, b *bucket, o *object) {
	for k, v := range o.Meta {
		if k == "x-amz-acl" || k == objectACL || k == objectOwner {
			continue
		}
		h.Set(k, v)
	}
	h.Set("Last-Modified", httpDate(o.Modified))
	h.Set("ETag", o.ETag)
	h.Set("Accept-Ranges", "bytes")
	h.Set("x-amz-server-side-encryption", sse(o))
	if b.Versioning != "" || o.VersionID != "null" {
		h.Set("x-amz-version-id", o.VersionID)
	}
	if o.StorageClass != "" && o.StorageClass != "STANDARD" {
		h.Set("x-amz-storage-class", o.StorageClass)
	}
	if len(o.Tags) > 0 {
		h.Set("x-amz-tagging-count", strconv.Itoa(len(o.Tags)))
	}
	if o.Parts > 0 {
		h.Set("x-amz-mp-parts-count", strconv.Itoa(o.Parts))
	}
}

// copySource parses x-amz-copy-source: "bucket/key" or "/bucket/key",
// URL-encoded, with an optional "?versionId=".
func (s *Service) copySource(rq *req) (bucket, key, version string, err error) {
	h := rq.r.Header.Get("X-Amz-Copy-Source")
	src, query, _ := strings.Cut(h, "?")
	src, uerr := url.PathUnescape(strings.TrimPrefix(src, "/"))
	if uerr != nil {
		return "", "", "", invalidArgument("x-amz-copy-source isn't URL-encoded correctly.")
	}
	var found bool
	if strings.HasPrefix(src, "arn:") {
		head, path, ok := strings.Cut(src, ":accesspoint/")
		if ok {
			name, rest, _ := strings.Cut(path, "/")
			bucket = head + ":accesspoint/" + name
			key, found = strings.CutPrefix(rest, "object/")
		}
	} else {
		bucket, key, found = strings.Cut(src, "/")
	}
	if !found || bucket == "" || key == "" {
		return "", "", "", invalidArgument("Copy Source must mention the source bucket and key: sourcebucket/sourcekey.")
	}
	if query != "" {
		v, _ := url.ParseQuery(query)
		version = v.Get("versionId")
	}
	source := &req{bucket: bucket}
	ap, err := s.resolveAccessPoint(rq.ctx, bucket, rq.caller.Region)
	if err != nil {
		return "", "", "", err
	}
	if ap != nil {
		source.bucket, source.accessPoint = ap.Bucket, ap
	}
	if err := protocol.Authorize(rq.ctx, "GetObject", source.authorizationFields(key, version)); err != nil {
		return "", "", "", err
	}
	bucket = source.bucket
	return bucket, key, version, nil
}

type copyObjectResult struct {
	XMLName           xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
	ETag              string   `xml:"ETag"`
	LastModified      string   `xml:"LastModified"`
	ChecksumCRC32     string   `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C    string   `xml:"ChecksumCRC32C,omitempty"`
	ChecksumCRC64NVME string   `xml:"ChecksumCRC64NVME,omitempty"`
	ChecksumSHA1      string   `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256    string   `xml:"ChecksumSHA256,omitempty"`
	ChecksumType      string   `xml:"ChecksumType,omitempty"`
}

func (r *copyObjectResult) setChecksum(alg, value string) {
	switch alg {
	case "CRC32":
		r.ChecksumCRC32 = value
	case "CRC32C":
		r.ChecksumCRC32C = value
	case "CRC64NVME":
		r.ChecksumCRC64NVME = value
	case "SHA1":
		r.ChecksumSHA1 = value
	case "SHA256":
		r.ChecksumSHA256 = value
	}
}

func (s *Service) copyObject(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	srcBucket, srcKey, srcVersion, err := s.copySource(rq)
	if err != nil {
		return err
	}
	if _, err := s.st.bucket(rq.ctx, s.st.db, srcBucket); err != nil {
		return err
	}
	if err := checkDirectoryCopy(srcBucket, rq.bucket); err != nil {
		return err
	}
	src, err := s.st.getObject(rq.ctx, s.st.db, srcBucket, srcKey, srcVersion)
	if err != nil {
		return err
	}
	if err := s.archiveGate(rq, nil, src, true); err != nil {
		return err
	}
	if m := rq.r.Header.Get("X-Amz-Copy-Source-If-Match"); m != "" && !etagMatches(m, src.ETag) {
		return preconditionFailed("x-amz-copy-source-If-Match")
	}
	if m := rq.r.Header.Get("X-Amz-Copy-Source-If-None-Match"); m != "" && etagMatches(m, src.ETag) {
		return preconditionFailed("x-amz-copy-source-If-None-Match")
	}
	replaceMeta := strings.EqualFold(rq.r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE")
	meta := maps.Clone(src.Meta)
	delete(meta, objectACL)
	delete(meta, objectOwner)
	delete(meta, "x-amz-acl")
	if replaceMeta {
		meta = objectMeta(rq.r)
	}
	if err := s.newObjectACL(rq, b, meta); err != nil {
		return err
	}
	tags := src.Tags
	if strings.EqualFold(rq.r.Header.Get("X-Amz-Tagging-Directive"), "REPLACE") {
		if tags, err = parseTagging(rq.r.Header.Get("X-Amz-Tagging")); err != nil {
			return err
		}
	}
	class := src.StorageClass
	if c := rq.r.Header.Get("X-Amz-Storage-Class"); c != "" {
		class = c
	}
	if srcBucket == rq.bucket && srcKey == rq.key && srcVersion == "" && !replaceMeta && class == src.StorageClass &&
		rq.r.Header.Get("X-Amz-Server-Side-Encryption") == "" {
		return s3Errorf(400, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	}
	alg := src.ChecksumAlg
	if alg == "" {
		alg = defaultChecksum
	}
	if a := rq.r.Header.Get("X-Amz-Checksum-Algorithm"); a != "" {
		alg = strings.ToUpper(a)
	}
	f, err := os.Open(s.st.blobPath(src.Blob))
	if err != nil {
		return err
	}
	wr, err := s.st.writeBlob(f, alg)
	f.Close()
	if err != nil {
		return err
	}
	o := &object{Key: rq.key, Size: wr.size, ETag: etagOf(wr.md5), Modified: s.now(), Blob: wr.blob, Meta: meta,
		Tags: tags, StorageClass: class, ChecksumAlg: alg, Checksum: wr.checksum}
	if alg != "" {
		o.ChecksumType = "FULL_OBJECT"
	}
	if err := s.commitVersion(rq, b, o); err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	writeVersionHeaders(w, b, o)
	if src.VersionID != "null" {
		w.Header().Set("x-amz-copy-source-version-id", src.VersionID)
	}
	w.Header().Set("x-amz-server-side-encryption", sse(o))
	res := copyObjectResult{ETag: o.ETag, LastModified: iso(o.Modified), ChecksumType: o.ChecksumType}
	res.setChecksum(alg, o.Checksum)
	writeXML(w, 200, res)
	s.notify(rq, b, "ObjectCreated:Copy", o)
	return nil
}

// deleted is the outcome of deleting a key or a version.
type deleted struct {
	Key                   string `xml:"Key"`
	VersionId             string `xml:"VersionId,omitempty"`
	DeleteMarker          bool   `xml:"DeleteMarker,omitempty"`
	DeleteMarkerVersionId string `xml:"DeleteMarkerVersionId,omitempty"`
}

// deleteKey deletes a version for good, or (without a version) the key:
// removes its null version in an unversioned bucket, or adds a delete
// marker in a versioned or suspended one.
func (s *Service) deleteKey(rq *req, b *bucket, key, versionID string) (deleted, string, error) {
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return deleted{}, "", err
	}
	defer tx.Rollback()
	var out deleted
	var blobs []string
	event := "ObjectRemoved:Delete"
	switch {
	case versionID != "":
		blob, marker, err := s.st.deleteVersion(rq.ctx, tx, b.Name, key, versionID)
		if err != nil {
			return deleted{}, "", err
		}
		blobs = append(blobs, blob)
		out = deleted{Key: key, VersionId: versionID, DeleteMarker: marker}
		if marker {
			out.DeleteMarkerVersionId = versionID
		}
	case b.Versioning == "":
		blob, _, err := s.st.deleteVersion(rq.ctx, tx, b.Name, key, "null")
		if err != nil {
			return deleted{}, "", err
		}
		blobs = append(blobs, blob)
		out = deleted{Key: key}
	default:
		m := &object{Key: key, DeleteMarker: true, Modified: s.now(), Meta: map[string]string{}, Tags: map[string]string{}}
		old, err := s.st.putVersion(rq.ctx, tx, b, m)
		if err != nil {
			return deleted{}, "", err
		}
		blobs = append(blobs, old...)
		out = deleted{Key: key, DeleteMarker: true, DeleteMarkerVersionId: m.VersionID}
		event = "ObjectRemoved:DeleteMarkerCreated"
	}
	if err := tx.Commit(); err != nil {
		return deleted{}, "", err
	}
	s.st.removeBlobs(blobs...)
	return out, event, nil
}

func (s *Service) deleteObject(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	if err := s.checkConditionalWrite(rq, s.st.db); err != nil {
		return err
	}
	d, event, err := s.deleteKey(rq, b, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return err
	}
	if d.DeleteMarker {
		w.Header().Set("x-amz-delete-marker", "true")
	}
	if v := d.VersionId; v != "" {
		w.Header().Set("x-amz-version-id", v)
	} else if v := d.DeleteMarkerVersionId; v != "" {
		w.Header().Set("x-amz-version-id", v)
	}
	w.WriteHeader(204)
	s.notify(rq, b, event, &object{Key: rq.key, VersionID: d.DeleteMarkerVersionId, Modified: s.now()})
	return nil
}

type deleteRequest struct {
	Quiet   bool `xml:"Quiet"`
	Objects []struct {
		Key       string `xml:"Key"`
		VersionId string `xml:"VersionId"`
	} `xml:"Object"`
}

type deleteError struct {
	Key       string `xml:"Key"`
	VersionId string `xml:"VersionId,omitempty"`
	Code      string `xml:"Code"`
	Message   string `xml:"Message"`
}

type deleteResult struct {
	XMLName xml.Name      `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
	Deleted []deleted     `xml:"Deleted"`
	Errors  []deleteError `xml:"Error"`
}

func (s *Service) deleteObjects(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	var in deleteRequest
	if err := readXML(bodyReader(rq.r), &in); err != nil {
		return err
	}
	if len(in.Objects) > 1000 {
		return malformedXML()
	}
	var out deleteResult
	for _, o := range in.Objects {
		if err := protocol.Authorize(rq.ctx, "DeleteObject", rq.authorizationFields(o.Key, o.VersionId)); err != nil {
			api := protocol.AsError(err)
			out.Errors = append(out.Errors, deleteError{Key: o.Key, VersionId: o.VersionId, Code: api.Code, Message: api.Message})
			continue
		}
		d, event, err := s.deleteKey(rq, b, o.Key, o.VersionId)
		if err != nil {
			out.Errors = append(out.Errors, deleteError{Key: o.Key, VersionId: o.VersionId, Code: "InternalError", Message: err.Error()})
			continue
		}
		if !in.Quiet {
			out.Deleted = append(out.Deleted, d)
		}
		s.notify(rq, b, event, &object{Key: o.Key, VersionID: d.DeleteMarkerVersionId, Modified: s.now()})
	}
	writeXML(w, 200, out)
	return nil
}

type tag struct {
	Key   string `xml:"Key" json:"Key"`
	Value string `xml:"Value" json:"Value"`
}

type tagging struct {
	XMLName xml.Name `xml:"Tagging"`
	TagSet  []tag    `xml:"TagSet>Tag"`
}

func sortedTags(m map[string]string) []tag {
	out := make([]tag, 0, len(m))
	for k, v := range m {
		out = append(out, tag{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (s *Service) getObjectTagging(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	o, err := s.st.getObject(rq.ctx, s.st.db, rq.bucket, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return err
	}
	writeVersionHeaders(w, b, o)
	out := tagging{TagSet: sortedTags(o.Tags)}
	out.XMLName.Space = XMLNS
	writeXML(w, 200, out)
	return nil
}

// updateObject changes a stored version's tags or metadata in place, as the
// tagging and ACL operations do, without making a new version.
func (s *Service) updateObject(rq *req, f func(o *object) error) (*bucket, *object, error) {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	o, err := s.st.getObject(rq.ctx, tx, rq.bucket, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return nil, nil, err
	}
	if err := f(o); err != nil {
		return nil, nil, err
	}
	meta, _ := json.Marshal(o.Meta)
	tags, _ := json.Marshal(o.Tags)
	if _, err := tx.ExecContext(rq.ctx, `UPDATE s3_objects SET meta = ?, tags = ? WHERE bucket = ? AND key = ? AND version_id = ?`,
		string(meta), string(tags), o.Bucket, o.Key, o.VersionID); err != nil {
		return nil, nil, err
	}
	return b, o, tx.Commit()
}

func (s *Service) putObjectTagging(w http.ResponseWriter, rq *req) error {
	var in tagging
	if err := readXML(bodyReader(rq.r), &in); err != nil {
		return err
	}
	tags := map[string]string{}
	for _, t := range in.TagSet {
		if _, dup := tags[t.Key]; dup {
			return s3Errorf(400, "InvalidTag", "Cannot provide multiple Tags with the same key")
		}
		tags[t.Key] = t.Value
	}
	if err := checkTags(tags); err != nil {
		return err
	}
	if err := authorizeTags(rq, "PutObjectTagging", in.TagSet); err != nil {
		return err
	}
	b, o, err := s.updateObject(rq, func(o *object) error { o.Tags = tags; return nil })
	if err != nil {
		return err
	}
	writeVersionHeaders(w, b, o)
	w.WriteHeader(200)
	s.notify(rq, b, "ObjectTagging:Put", o)
	return nil
}

func (s *Service) deleteObjectTagging(w http.ResponseWriter, rq *req) error {
	b, o, err := s.updateObject(rq, func(o *object) error { o.Tags = map[string]string{}; return nil })
	if err != nil {
		return err
	}
	writeVersionHeaders(w, b, o)
	w.WriteHeader(204)
	s.notify(rq, b, "ObjectTagging:Delete", o)
	return nil
}

func (s *Service) getObjectAcl(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	o, err := s.st.getObject(rq.ctx, s.st.db, rq.bucket, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return err
	}
	ownership, err := s.objectOwnership(rq.ctx, b.Name)
	if err != nil {
		return err
	}
	if ownership == "BucketOwnerEnforced" {
		writeRaw(w, cannedACL(b.Account, "private"))
	} else {
		writeRaw(w, storedObjectACL(o, b))
	}
	return nil
}

func (s *Service) putObjectAcl(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	ownership, err := s.objectOwnership(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if ownership == "BucketOwnerEnforced" {
		return aclNotSupported()
	}
	data, err := io.ReadAll(io.LimitReader(bodyReader(rq.r), 10<<20))
	if err != nil {
		return err
	}
	blocked, err := s.publicACLBlocked(rq)
	if err != nil {
		return err
	}
	_, _, err = s.updateObject(rq, func(o *object) error {
		body, err := parseACL(rq.r, objectACLAccount(o, b), b.Account, data, false)
		if err != nil {
			return err
		}
		if blocked {
			if err := denyPublicACL(body); err != nil {
				return err
			}
		}
		o.Meta[objectACL] = string(body)
		return nil
	})

	if err != nil {
		return err
	}
	w.WriteHeader(200)
	return nil
}

type objectAttributes struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ GetObjectAttributesResponse"`
	ETag     string   `xml:"ETag,omitempty"`
	Checksum *struct {
		ChecksumCRC32     string `xml:"ChecksumCRC32,omitempty"`
		ChecksumCRC32C    string `xml:"ChecksumCRC32C,omitempty"`
		ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME,omitempty"`
		ChecksumSHA1      string `xml:"ChecksumSHA1,omitempty"`
		ChecksumSHA256    string `xml:"ChecksumSHA256,omitempty"`
		ChecksumType      string `xml:"ChecksumType,omitempty"`
	} `xml:"Checksum,omitempty"`
	ObjectParts *struct {
		TotalPartsCount int `xml:"TotalPartsCount"`
	} `xml:"ObjectParts,omitempty"`
	StorageClass string `xml:"StorageClass,omitempty"`
	ObjectSize   *int64 `xml:"ObjectSize,omitempty"`
}

func (s *Service) getObjectAttributes(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	o, err := s.st.getObject(rq.ctx, s.st.db, rq.bucket, rq.key, rq.q.Get("versionId"))
	if err != nil {
		return err
	}
	var want []string
	for _, v := range rq.r.Header.Values("X-Amz-Object-Attributes") {
		for _, a := range strings.Split(v, ",") {
			want = append(want, strings.TrimSpace(a))
		}
	}
	var out objectAttributes
	for _, a := range want {
		switch a {
		case "ETag":
			out.ETag = strings.Trim(o.ETag, `"`)
		case "StorageClass":
			out.StorageClass = o.StorageClass
		case "ObjectSize":
			out.ObjectSize = &o.Size
		case "ObjectParts":
			if o.Parts > 0 {
				out.ObjectParts = &struct {
					TotalPartsCount int `xml:"TotalPartsCount"`
				}{o.Parts}
			}
		case "Checksum":
			if o.ChecksumAlg != "" {
				r := copyObjectResult{}
				r.setChecksum(o.ChecksumAlg, o.Checksum)
				out.Checksum = &struct {
					ChecksumCRC32     string `xml:"ChecksumCRC32,omitempty"`
					ChecksumCRC32C    string `xml:"ChecksumCRC32C,omitempty"`
					ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME,omitempty"`
					ChecksumSHA1      string `xml:"ChecksumSHA1,omitempty"`
					ChecksumSHA256    string `xml:"ChecksumSHA256,omitempty"`
					ChecksumType      string `xml:"ChecksumType,omitempty"`
				}{r.ChecksumCRC32, r.ChecksumCRC32C, r.ChecksumCRC64NVME, r.ChecksumSHA1, r.ChecksumSHA256, o.ChecksumType}
			}
		}
	}
	w.Header().Set("Last-Modified", httpDate(o.Modified))
	writeVersionHeaders(w, b, o)
	writeXML(w, 200, out)
	return nil
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func isoMillis(ms int64) string { return iso(time.UnixMilli(ms)) }

// md5Hex is a hex MD5, for multipart ETags.
func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

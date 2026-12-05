package s3

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// minPartSize is S3's smallest part, except for the last.
const minPartSize = 5 << 20

type upload struct {
	ID           string
	Bucket       string
	Key          string
	Initiated    time.Time
	Meta         map[string]string
	Tags         map[string]string
	StorageClass string
	ChecksumAlg  string
	ChecksumType string
}

func (s *Service) loadUpload(rq *req, q querier, id string) (*upload, error) {
	u := upload{ID: id}
	var initiated int64
	var meta, tags string
	err := q.QueryRowContext(rq.ctx, `SELECT bucket, key, initiated, meta, tags, storage_class, checksum_alg, checksum_type FROM s3_uploads WHERE upload_id = ?`, id).
		Scan(&u.Bucket, &u.Key, &initiated, &meta, &tags, &u.StorageClass, &u.ChecksumAlg, &u.ChecksumType)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (u.Bucket != rq.bucket || u.Key != rq.key)) {
		return nil, noSuchUpload(id)
	}
	if err != nil {
		return nil, err
	}
	u.Initiated = time.UnixMilli(initiated).UTC()
	json.Unmarshal([]byte(meta), &u.Meta)
	json.Unmarshal([]byte(tags), &u.Tags)
	return &u, nil
}

type initiateResult struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadId string   `xml:"UploadId"`
}

func (s *Service) createMultipartUpload(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	objectMetadata := objectMeta(rq.r)
	if err := s.newObjectACL(rq, b, objectMetadata); err != nil {
		return err
	}
	tags, err := parseTagging(rq.r.Header.Get("X-Amz-Tagging"))
	if err != nil {
		return err
	}
	alg := strings.ToUpper(rq.r.Header.Get("X-Amz-Checksum-Algorithm"))
	ctype := ""
	if alg != "" {
		if newChecksum(alg) == nil {
			return invalidArgument("x-amz-checksum-algorithm %q isn't one S3 supports.", alg)
		}
		ctype = strings.ToUpper(rq.r.Header.Get("X-Amz-Checksum-Type"))
		if ctype == "" {
			ctype = "COMPOSITE"
			if alg == "CRC64NVME" {
				ctype = "FULL_OBJECT"
			}
		}
	}
	id := strings.ReplaceAll(uuid.NewString(), "-", "")
	meta, _ := json.Marshal(objectMetadata)
	tagJSON, _ := json.Marshal(tags)
	if _, err := s.st.db.ExecContext(rq.ctx, `INSERT INTO s3_uploads (upload_id, bucket, key, initiated, meta, tags, storage_class, checksum_alg, checksum_type) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, rq.bucket, rq.key, s.now().UnixMilli(), string(meta), string(tagJSON), storageClass(rq.r), alg, ctype); err != nil {
		return err
	}
	if alg != "" {
		w.Header().Set("x-amz-checksum-algorithm", alg)
		w.Header().Set("x-amz-checksum-type", ctype)
	}
	writeXML(w, 200, initiateResult{Bucket: rq.bucket, Key: rq.key, UploadId: id})
	return nil
}

type copyPartResult struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
	ETag         string   `xml:"ETag"`
	LastModified string   `xml:"LastModified"`
}

// uploadPart serves UploadPart and UploadPartCopy.
func (s *Service) uploadPart(w http.ResponseWriter, rq *req) error {
	n, err := strconv.Atoi(rq.q.Get("partNumber"))
	if err != nil || n < 1 || n > 10000 {
		return invalidArgument("Part number must be an integer between 1 and 10000, inclusive")
	}
	u, err := s.loadUpload(rq, s.st.db, rq.q.Get("uploadId"))
	if err != nil {
		return err
	}
	var wr written
	copied := rq.r.Header.Get("X-Amz-Copy-Source") != ""
	if copied {
		wr, err = s.copyPart(rq, u)
	} else {
		rd, trailers := body(rq.r)
		var alg string
		wr, alg, err = s.saveBody(rq.r, rd, trailers)
		if err == nil && u.ChecksumAlg != "" && alg != "" && alg != u.ChecksumAlg {
			s.st.removeBlobs(wr.blob)
			err = invalidArgument("Checksum Type mismatch occurred, expected checksum Type: %s, actual checksum Type: %s", strings.ToLower(u.ChecksumAlg), strings.ToLower(alg))
		}
	}
	if err != nil {
		return err
	}
	etag := etagOf(wr.md5)
	var oldBlob string
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	defer tx.Rollback()
	if _, err := s.loadUpload(rq, tx, u.ID); err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	tx.QueryRowContext(rq.ctx, `SELECT blob FROM s3_parts WHERE upload_id = ? AND part_number = ?`, u.ID, n).Scan(&oldBlob)
	if _, err := tx.ExecContext(rq.ctx, `INSERT OR REPLACE INTO s3_parts (upload_id, part_number, size, etag, modified, blob, checksum) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		u.ID, n, wr.size, etag, s.now().UnixMilli(), wr.blob, wr.checksum); err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	if err := tx.Commit(); err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	s.st.removeBlobs(oldBlob)
	if copied {
		writeXML(w, 200, copyPartResult{ETag: etag, LastModified: iso(s.now())})
		return nil
	}
	w.Header().Set("ETag", etag)
	if wr.checksum != "" {
		w.Header().Set(checksumHeader(u.ChecksumAlg), wr.checksum)
	}
	w.WriteHeader(200)
	return nil
}

func (s *Service) copyPart(rq *req, u *upload) (written, error) {
	srcBucket, srcKey, srcVersion, err := s.copySource(rq)
	if err != nil {
		return written{}, err
	}
	if _, err := s.st.bucket(rq.ctx, s.st.db, srcBucket); err != nil {
		return written{}, err
	}
	src, err := s.st.getObject(rq.ctx, s.st.db, srcBucket, srcKey, srcVersion)
	if err != nil {
		return written{}, err
	}
	f, err := os.Open(s.st.blobPath(src.Blob))
	if err != nil {
		return written{}, err
	}
	defer f.Close()
	var rd io.Reader = f
	if h := rq.r.Header.Get("X-Amz-Copy-Source-Range"); h != "" {
		rng, ok, satisfiable := parseRange(h, src.Size)
		if !ok || !satisfiable {
			return written{}, invalidArgument("The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy")
		}
		rd = io.NewSectionReader(f, rng.start, rng.end-rng.start+1)
	}
	return s.st.writeBlob(rd, u.ChecksumAlg)
}

type completedPart struct {
	PartNumber        int    `xml:"PartNumber"`
	ETag              string `xml:"ETag"`
	ChecksumCRC32     string `xml:"ChecksumCRC32"`
	ChecksumCRC32C    string `xml:"ChecksumCRC32C"`
	ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME"`
	ChecksumSHA1      string `xml:"ChecksumSHA1"`
	ChecksumSHA256    string `xml:"ChecksumSHA256"`
}

type completeRequest struct {
	Parts []completedPart `xml:"Part"`
}

type completeResult struct {
	XMLName           xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
	Location          string   `xml:"Location"`
	Bucket            string   `xml:"Bucket"`
	Key               string   `xml:"Key"`
	ETag              string   `xml:"ETag"`
	ChecksumCRC32     string   `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C    string   `xml:"ChecksumCRC32C,omitempty"`
	ChecksumCRC64NVME string   `xml:"ChecksumCRC64NVME,omitempty"`
	ChecksumSHA1      string   `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256    string   `xml:"ChecksumSHA256,omitempty"`
	ChecksumType      string   `xml:"ChecksumType,omitempty"`
}

type storedPart struct {
	number   int
	size     int64
	etag     string
	blob     string
	checksum string
}

func (s *Service) completeMultipartUpload(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	u, err := s.loadUpload(rq, s.st.db, rq.q.Get("uploadId"))
	if err != nil {
		return err
	}
	var in completeRequest
	if err := readXML(bodyReader(rq.r), &in); err != nil {
		return err
	}
	if len(in.Parts) == 0 {
		return malformedXML()
	}
	stored := map[int]storedPart{}
	rows, err := s.st.db.QueryContext(rq.ctx, `SELECT part_number, size, etag, blob, checksum FROM s3_parts WHERE upload_id = ?`, u.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p storedPart
		if err := rows.Scan(&p.number, &p.size, &p.etag, &p.blob, &p.checksum); err != nil {
			rows.Close()
			return err
		}
		stored[p.number] = p
	}
	rows.Close()
	var parts []storedPart
	prev := 0
	for i, p := range in.Parts {
		if p.PartNumber <= prev {
			return s3Errorf(400, "InvalidPartOrder", "The list of parts was not in ascending order. Parts must be ordered by part number.")
		}
		prev = p.PartNumber
		sp, ok := stored[p.PartNumber]
		if !ok || strings.Trim(p.ETag, `"`) != strings.Trim(sp.etag, `"`) {
			return s3Errorf(400, "InvalidPart", "One or more of the specified parts could not be found.  The part may not have been uploaded, or the specified entity tag may not match the part's entity tag.")
		}
		if i < len(in.Parts)-1 && sp.size < minPartSize {
			return s3Errorf(400, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed size")
		}
		parts = append(parts, sp)
	}

	// The object's body is the parts joined. Its ETag is the MD5 of the
	// parts' MD5s, with the part count.
	readers := make([]io.Reader, 0, len(parts))
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	var md5s []byte
	for _, p := range parts {
		f, err := os.Open(s.st.blobPath(p.blob))
		if err != nil {
			return err
		}
		files = append(files, f)
		readers = append(readers, f)
		sum, _ := hex.DecodeString(strings.Trim(p.etag, `"`))
		md5s = append(md5s, sum...)
	}
	fullAlg := ""
	if u.ChecksumType == "FULL_OBJECT" {
		fullAlg = u.ChecksumAlg
	}
	if u.ChecksumAlg == "" {
		fullAlg = defaultChecksum
		u.ChecksumAlg, u.ChecksumType = defaultChecksum, "FULL_OBJECT"
	}
	wr, err := s.st.writeBlob(io.MultiReader(readers...), fullAlg)
	if err != nil {
		return err
	}
	checksum := wr.checksum
	if u.ChecksumAlg != "" && u.ChecksumType == "COMPOSITE" {
		checksum = compositeChecksum(u.ChecksumAlg, parts)
	}
	o := &object{Key: u.Key, Size: wr.size, ETag: fmt.Sprintf(`"%s-%d"`, md5Hex(md5s), len(parts)), Modified: s.now(), Blob: wr.blob,
		Meta: u.Meta, Tags: u.Tags, StorageClass: u.StorageClass, ChecksumAlg: u.ChecksumAlg, Checksum: checksum, ChecksumType: u.ChecksumType, Parts: len(parts)}
	if o.Meta == nil {
		o.Meta = map[string]string{}
	}
	if o.Tags == nil {
		o.Tags = map[string]string{}
	}

	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	defer tx.Rollback()
	if _, err := s.loadUpload(rq, tx, u.ID); err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	old, err := s.st.putVersion(rq.ctx, tx, b, o)
	if err == nil {
		_, err = tx.ExecContext(rq.ctx, `DELETE FROM s3_parts WHERE upload_id = ?`, u.ID)
	}
	if err == nil {
		_, err = tx.ExecContext(rq.ctx, `DELETE FROM s3_uploads WHERE upload_id = ?`, u.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		s.st.removeBlobs(wr.blob)
		return err
	}
	var partBlobs []string
	for _, p := range stored {
		partBlobs = append(partBlobs, p.blob)
	}
	s.st.removeBlobs(append(old, partBlobs...)...)

	writeVersionHeaders(w, b, o)
	w.Header().Set("x-amz-server-side-encryption", sse(o))
	res := completeResult{Location: fmt.Sprintf("http://%s/%s/%s", rq.r.Host, b.Name, u.Key), Bucket: b.Name, Key: u.Key, ETag: o.ETag, ChecksumType: o.ChecksumType}
	cr := copyObjectResult{}
	cr.setChecksum(o.ChecksumAlg, o.Checksum)
	res.ChecksumCRC32, res.ChecksumCRC32C, res.ChecksumCRC64NVME, res.ChecksumSHA1, res.ChecksumSHA256 =
		cr.ChecksumCRC32, cr.ChecksumCRC32C, cr.ChecksumCRC64NVME, cr.ChecksumSHA1, cr.ChecksumSHA256
	writeXML(w, 200, res)
	s.notify(rq, b, "ObjectCreated:CompleteMultipartUpload", o)
	return nil
}

// compositeChecksum is a multipart object's COMPOSITE checksum: the checksum
// of the parts' checksums, with the part count.
func compositeChecksum(alg string, parts []storedPart) string {
	h := newChecksum(alg)
	for _, p := range parts {
		raw, _ := base64.StdEncoding.DecodeString(p.checksum)
		h.Write(raw)
	}
	return fmt.Sprintf("%s-%d", encodeChecksum(h), len(parts))
}

func (s *Service) abortMultipartUpload(w http.ResponseWriter, rq *req) error {
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u, err := s.loadUpload(rq, tx, rq.q.Get("uploadId"))
	if err != nil {
		return err
	}
	blobs, err := s.st.abortUpload(rq.ctx, tx, u.ID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.st.removeBlobs(blobs...)
	w.WriteHeader(204)
	return nil
}

func (s *store) abortUpload(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	blobs, err := queryRows(ctx, tx, `SELECT blob FROM s3_parts WHERE upload_id = ?`, func(rows *sql.Rows) (string, error) {
		var blob string
		err := rows.Scan(&blob)
		return blob, err
	}, id)
	if err != nil {
		return nil, err
	}
	for _, query := range []string{`DELETE FROM s3_parts WHERE upload_id = ?`, `DELETE FROM s3_uploads WHERE upload_id = ?`} {
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return nil, err
		}
	}
	return blobs, nil
}

type partEntry struct {
	PartNumber   int    `xml:"PartNumber"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	Checksum     string `xml:"-"`
}

type listPartsResult struct {
	XMLName              xml.Name    `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
	Bucket               string      `xml:"Bucket"`
	Key                  string      `xml:"Key"`
	UploadId             string      `xml:"UploadId"`
	PartNumberMarker     int         `xml:"PartNumberMarker"`
	NextPartNumberMarker int         `xml:"NextPartNumberMarker,omitempty"`
	MaxParts             int         `xml:"MaxParts"`
	IsTruncated          bool        `xml:"IsTruncated"`
	StorageClass         string      `xml:"StorageClass"`
	ChecksumAlgorithm    string      `xml:"ChecksumAlgorithm,omitempty"`
	ChecksumType         string      `xml:"ChecksumType,omitempty"`
	Initiator            owner       `xml:"Initiator"`
	Owner                owner       `xml:"Owner"`
	Parts                []partEntry `xml:"Part"`
}

func (s *Service) listParts(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	u, err := s.loadUpload(rq, s.st.db, rq.q.Get("uploadId"))
	if err != nil {
		return err
	}
	marker, _ := strconv.Atoi(rq.q.Get("part-number-marker"))
	max := 1000
	if v := rq.q.Get("max-parts"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			max = min(n, 1000)
		}
	}
	rows, err := s.st.db.QueryContext(rq.ctx, `SELECT part_number, modified, etag, size FROM s3_parts WHERE upload_id = ? AND part_number > ? ORDER BY part_number LIMIT ?`,
		u.ID, marker, max+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	ow := ownerOf(b.Account)
	out := listPartsResult{Bucket: b.Name, Key: u.Key, UploadId: u.ID, PartNumberMarker: marker, MaxParts: max, StorageClass: u.StorageClass,
		ChecksumAlgorithm: u.ChecksumAlg, ChecksumType: u.ChecksumType, Initiator: ow, Owner: ow}
	for rows.Next() {
		var p partEntry
		var modified int64
		if err := rows.Scan(&p.PartNumber, &modified, &p.ETag, &p.Size); err != nil {
			return err
		}
		p.LastModified = isoMillis(modified)
		out.Parts = append(out.Parts, p)
	}
	if len(out.Parts) > max {
		out.Parts = out.Parts[:max]
		out.IsTruncated = true
		out.NextPartNumberMarker = out.Parts[max-1].PartNumber
	}
	writeXML(w, 200, out)
	return nil
}

type uploadEntry struct {
	Key          string `xml:"Key"`
	UploadId     string `xml:"UploadId"`
	Initiator    owner  `xml:"Initiator"`
	Owner        owner  `xml:"Owner"`
	StorageClass string `xml:"StorageClass"`
	Initiated    string `xml:"Initiated"`
}

type listUploadsResult struct {
	XMLName            xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
	Bucket             string         `xml:"Bucket"`
	KeyMarker          string         `xml:"KeyMarker"`
	UploadIdMarker     string         `xml:"UploadIdMarker"`
	NextKeyMarker      string         `xml:"NextKeyMarker,omitempty"`
	NextUploadIdMarker string         `xml:"NextUploadIdMarker,omitempty"`
	Prefix             string         `xml:"Prefix"`
	Delimiter          string         `xml:"Delimiter,omitempty"`
	MaxUploads         int            `xml:"MaxUploads"`
	IsTruncated        bool           `xml:"IsTruncated"`
	Uploads            []uploadEntry  `xml:"Upload"`
	CommonPrefixes     []commonPrefix `xml:"CommonPrefixes"`
}

func (s *Service) listMultipartUploads(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	prefix := rq.q.Get("prefix")
	max := 1000
	if v := rq.q.Get("max-uploads"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			max = min(n, 1000)
		}
	}
	rows, err := s.st.db.QueryContext(rq.ctx, `SELECT upload_id, key, initiated, storage_class FROM s3_uploads WHERE bucket = ? AND key >= ? AND key < ? AND key > ?
		ORDER BY key, initiated LIMIT ?`, b.Name, prefix, prefix+afterAll, rq.q.Get("key-marker"), max+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	ow := ownerOf(b.Account)
	out := listUploadsResult{Bucket: b.Name, KeyMarker: rq.q.Get("key-marker"), UploadIdMarker: rq.q.Get("upload-id-marker"), Prefix: prefix, MaxUploads: max}
	for rows.Next() {
		var e uploadEntry
		var initiated int64
		if err := rows.Scan(&e.UploadId, &e.Key, &initiated, &e.StorageClass); err != nil {
			return err
		}
		e.Initiated, e.Initiator, e.Owner = isoMillis(initiated), ow, ow
		out.Uploads = append(out.Uploads, e)
	}
	if len(out.Uploads) > max {
		out.Uploads = out.Uploads[:max]
		out.IsTruncated = true
		last := out.Uploads[max-1]
		out.NextKeyMarker, out.NextUploadIdMarker = last.Key, last.UploadId
	}
	writeXML(w, 200, out)
	return nil
}

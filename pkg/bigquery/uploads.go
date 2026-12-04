package bigquery

// Resumable uploads of a load job's file (Python's load_table_from_file
// sends one even for a small file), which the emulator doesn't take:
// local-stack keeps the session, collects the file, and sends the job to
// the emulator as a multipart upload once the last byte is in.

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"regexp"
	"strconv"
)

// upload is a resumable upload in progress.
type upload struct {
	project string
	meta    []byte // the job, as JSON
	data    bytes.Buffer
}

// contentRange reads "bytes A-B/T", "bytes A-B/*" or "bytes */T". first
// is -1 for "*"; total is -1 when unknown.
var contentRange = regexp.MustCompile(`^bytes (\*|(\d+)-(\d+))/(\*|\d+)$`)

func parseContentRange(h string) (first, total int64, ok bool) {
	m := contentRange.FindStringSubmatch(h)
	if m == nil {
		return 0, 0, false
	}
	first, total = -1, -1
	if m[1] != "*" {
		first, _ = strconv.ParseInt(m[2], 10, 64)
	}
	if m[4] != "*" {
		total, _ = strconv.ParseInt(m[4], 10, 64)
	}
	return first, total, true
}

// resumable starts a session (POST) or takes a chunk of one (PUT).
func (h *handler) resumable() (*reply, error) {
	if h.r.Method == http.MethodPost {
		b := make([]byte, 16)
		rand.Read(b)
		id := hex.EncodeToString(b)
		h.s.mu.Lock()
		h.s.uploads[id] = &upload{project: h.rt.project, meta: h.body}
		h.s.mu.Unlock()
		loc := h.base + "/upload/bigquery/v2/projects/" + h.rt.project + "/jobs?uploadType=resumable&upload_id=" + id
		return &reply{status: http.StatusOK, header: http.Header{"Location": {loc}}}, nil
	}
	id := h.r.URL.Query().Get("upload_id")
	h.s.mu.Lock()
	up := h.s.uploads[id]
	h.s.mu.Unlock()
	if up == nil || up.project != h.rt.project || h.r.Method != http.MethodPut {
		return nil, notFound("No upload %q is in progress.", id)
	}
	first, total, ok := parseContentRange(h.r.Header.Get("Content-Range"))
	if !ok && len(h.body) > 0 {
		return nil, &apiError{http.StatusBadRequest, "invalid", "Content-Range isn't valid: " + h.r.Header.Get("Content-Range")}
	}
	if !ok { // a whole file in one PUT, no Content-Range
		first, total = 0, int64(len(h.body))
	}
	if first >= 0 && first == int64(up.data.Len()) {
		up.data.Write(h.body)
	}
	have := int64(up.data.Len())
	if total < 0 || have < total {
		res := &reply{status: http.StatusPermanentRedirect, header: http.Header{}} // 308: send the rest
		if have > 0 {
			res.header.Set("Range", fmt.Sprintf("bytes=0-%d", have-1))
		}
		return res, nil
	}
	h.s.mu.Lock()
	delete(h.s.uploads, id)
	h.s.mu.Unlock()
	// The whole file is in: the job goes to the emulator as a multipart upload.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	pw, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	pw.Write(up.meta)
	pw, _ = mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	pw.Write(up.data.Bytes())
	mw.Close()
	h.body, h.method, h.query, h.ctype = buf.Bytes(), http.MethodPost, "uploadType=multipart", "multipart/related; boundary="+mw.Boundary()
	return h.insertUpload()
}

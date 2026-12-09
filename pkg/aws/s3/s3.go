// Package s3 emulates Amazon S3 (restXml): buckets, objects with versions,
// multipart uploads, presigned URLs, tags, CORS, event notifications, and
// the bucket settings Terraform manages, stored as sent and returned as sent.
//
// S3 is served by a hand-written HTTP handler rather than the operation
// table the JSON and query services use: its requests are routed by method,
// path and query subresource, and its bodies are streamed. The table holds
// the operations the console calls (see table.go).
package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// XMLNS is S3's XML namespace.
const XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

// Service is S3.
type Service struct {
	metricSink awslocal.MetricSink
	st         *store
	targets    *awslocal.Targets
	now        func() time.Time
	table      *protocol.Table
	pending    pendingGets // Object Lambda GETs waiting for WriteGetObjectResponse
	// dockerHost makes the presigned URLs Object Lambda gives functions name
	// host.docker.internal for a loopback edge, so a function in a container can reach it.
	dockerHost bool
}

// SetDockerCallbacks makes URLs handed to Lambda containers reach the host.
func (s *Service) SetDockerCallbacks(on bool) { s.dockerHost = on }

// Open opens S3's state. targets carries event notifications; it may be nil.
func Open(stateDir string, targets *awslocal.Targets, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	st, err := openStore(stateDir)
	if err != nil {
		return nil, err
	}
	s := &Service{st: st, targets: targets, now: now}
	s.table = s.newTable()
	return s, nil
}

// Close closes the database.
func (s *Service) Close() error { return s.st.close() }

// Table is the operations the console calls.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves S3's REST API.
func (s *Service) Handler() http.Handler { return http.HandlerFunc(s.serve) }

// s3Error is an S3 error response.
type s3Error struct {
	status   int
	code     string
	message  string
	resource map[string]string // extra elements: Key, BucketName, VersionId...
	headers  map[string]string
}

func (e *s3Error) Error() string { return e.code + ": " + e.message }

func s3Errorf(status int, code, format string, args ...any) *s3Error {
	return &s3Error{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

func noSuchBucket(name string) *s3Error {
	e := s3Errorf(404, "NoSuchBucket", "The specified bucket does not exist")
	e.resource = map[string]string{"BucketName": name}
	return e
}

func noSuchKey(key string) *s3Error {
	e := s3Errorf(404, "NoSuchKey", "The specified key does not exist.")
	e.resource = map[string]string{"Key": key}
	return e
}

func noSuchVersion(key, version string) *s3Error {
	e := s3Errorf(404, "NoSuchVersion", "The specified version does not exist.")
	e.resource = map[string]string{"Key": key, "VersionId": version}
	return e
}

func noSuchUpload(id string) *s3Error {
	e := s3Errorf(404, "NoSuchUpload", "The specified upload does not exist. The upload ID may be invalid, or the upload may have been aborted or completed.")
	e.resource = map[string]string{"UploadId": id}
	return e
}

func invalidArgument(format string, args ...any) *s3Error {
	return s3Errorf(400, "InvalidArgument", format, args...)
}

func malformedXML() *s3Error {
	return s3Errorf(400, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var e *s3Error
	if !errors.As(err, &e) {
		var pe *protocol.Error
		if errors.As(err, &pe) {
			e = &s3Error{status: pe.Status, code: pe.Code, message: pe.Message}
		} else {
			e = s3Errorf(500, "InternalError", "%v", err)
		}
	}
	for k, v := range e.headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("x-amz-request-id", protocol.RequestID())
	if r.Method == http.MethodHead {
		w.WriteHeader(e.status)
		return
	}
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString("<Error><Code>")
	xml.EscapeText(&b, []byte(e.code))
	b.WriteString("</Code><Message>")
	xml.EscapeText(&b, []byte(e.message))
	b.WriteString("</Message>")
	for _, k := range []string{"BucketName", "Key", "VersionId", "UploadId", "Condition", "StorageClass", "AccessTier"} {
		if v, ok := e.resource[k]; ok {
			fmt.Fprintf(&b, "<%s>", k)
			xml.EscapeText(&b, []byte(v))
			fmt.Fprintf(&b, "</%s>", k)
		}
	}
	b.WriteString("<RequestId>" + protocol.RequestID() + "</RequestId></Error>")
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(e.status)
	w.Write(b.Bytes())
}

func writeXML(w http.ResponseWriter, status int, v any) {
	data, err := xml.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	w.Write([]byte(xml.Header))
	w.Write(data)
}

// req is one S3 request, routed.
type req struct {
	r           *http.Request
	ctx         context.Context
	caller      protocol.Caller
	bucket      string
	key         string
	q           url.Values
	accessPoint *accessPoint
}

func (rq *req) has(sub string) bool { _, ok := rq.q[sub]; return ok }

// target splits a request into bucket and key: virtual-hosted
// (bucket.s3.anything, or bucket.localhost) or path-style (/bucket/key).
func target(r *http.Request) (bucket, key string) {
	host := r.Host
	if h, _, err := splitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	if _, rest, ok := awslocal.SplitVPCEndpointHost(host); ok {
		host = rest // a VPC endpoint's name: NAME.vpce-ID.s3.REGION.vpce.localhost
	}
	vhost := ""
	if d := directoryHost(host); d != "" {
		vhost = d
	} else if alias := mrapHost(host); alias != "" {
		vhost = alias
	} else if olap := objectLambdaHost(host); olap != "" {
		vhost = olap
	} else if ap := accessPointHost(host); ap != "" {
		vhost = ap
	} else if i := strings.Index(host, ".s3."); i > 0 {
		vhost = host[:i]
	} else if b, ok := strings.CutSuffix(host, ".s3"); ok && b != "" {
		vhost = b
	} else if b, ok := strings.CutSuffix(host, ".localhost"); ok && b != "" && b != "s3" {
		vhost = b
	}
	path := r.URL.EscapedPath()
	unescape := func(p string) string {
		if u, err := url.PathUnescape(p); err == nil {
			return u
		}
		return p
	}
	if vhost != "" {
		return vhost, unescape(strings.TrimPrefix(path, "/"))
	}
	rest := strings.TrimPrefix(path, "/")
	if arn, key, ok := accessPointPath(rest); ok {
		return arn, key
	}
	if arn, key, ok := objectLambdaPath(rest); ok {
		return arn, key
	}
	b, k, _ := strings.Cut(rest, "/")
	return unescape(b), unescape(k)
}

func splitHostPort(h string) (string, string, error) {
	i := strings.LastIndex(h, ":")
	if i < 0 || strings.HasSuffix(h, "]") {
		return h, "", errors.New("no port")
	}
	return h[:i], h[i+1:], nil
}

// operation names the S3 operation a request is: by method, whether it names
// a bucket and a key, and its query subresources.
func operation(method string, bucket, key string, q url.Values, h http.Header) string {
	has := func(s string) bool { _, ok := q[s]; return ok }
	if bucket == "" {
		if method == http.MethodGet {
			if q.Get("x-id") == "ListDirectoryBuckets" {
				return "ListDirectoryBuckets"
			}
			return "ListBuckets"
		}
		return ""
	}
	if key == "" {
		if method == http.MethodGet && has("session") {
			return "CreateSession"
		}
		if has("metrics") {
			switch method {
			case http.MethodGet:
				if q.Get("id") == "" {
					return "ListBucketMetricsConfigurations"
				}
				return "GetBucketMetricsConfiguration"
			case http.MethodPut:
				return "PutBucketMetricsConfiguration"
			case http.MethodDelete:
				return "DeleteBucketMetricsConfiguration"
			}
		}
		if has("intelligent-tiering") {
			switch method {
			case http.MethodGet:
				if q.Get("id") == "" {
					return "ListBucketIntelligentTieringConfigurations"
				}
				return "GetBucketIntelligentTieringConfiguration"
			case http.MethodPut:
				return "PutBucketIntelligentTieringConfiguration"
			case http.MethodDelete:
				return "DeleteBucketIntelligentTieringConfiguration"
			}
		}
		for _, sub := range bucketSubresources {
			if has(sub.query) {
				switch method {
				case http.MethodGet:
					return "GetBucket" + sub.name
				case http.MethodPut:
					return "PutBucket" + sub.name
				case http.MethodDelete:
					return "DeleteBucket" + sub.name
				}
			}
		}
		switch method {
		case http.MethodGet:
			switch {
			case has("location"):
				return "GetBucketLocation"
			case has("uploads"):
				return "ListMultipartUploads"
			case has("versions"):
				return "ListObjectVersions"
			case has("policyStatus"):
				return "GetBucketPolicyStatus"
			case q.Get("list-type") == "2":
				return "ListObjectsV2"
			}
			return "ListObjects"
		case http.MethodPut:
			return "CreateBucket"
		case http.MethodDelete:
			return "DeleteBucket"
		case http.MethodHead:
			return "HeadBucket"
		case http.MethodPost:
			if has("delete") {
				return "DeleteObjects"
			}
		}
		return ""
	}
	switch method {
	case http.MethodGet:
		switch {
		case has("uploadId"):
			return "ListParts"
		case has("tagging"):
			return "GetObjectTagging"
		case has("acl"):
			return "GetObjectAcl"
		case has("attributes"):
			return "GetObjectAttributes"
		case has("retention"):
			return "GetObjectRetention"
		case has("legal-hold"):
			return "GetObjectLegalHold"
		}
		return "GetObject"
	case http.MethodHead:
		return "HeadObject"
	case http.MethodPut:
		switch {
		case has("partNumber") && has("uploadId"):
			if h.Get("X-Amz-Copy-Source") != "" {
				return "UploadPartCopy"
			}
			return "UploadPart"
		case has("tagging"):
			return "PutObjectTagging"
		case has("acl"):
			return "PutObjectAcl"
		case has("retention"):
			return "PutObjectRetention"
		case has("legal-hold"):
			return "PutObjectLegalHold"
		case h.Get("X-Amz-Copy-Source") != "":
			return "CopyObject"
		}
		return "PutObject"
	case http.MethodDelete:
		switch {
		case has("uploadId"):
			return "AbortMultipartUpload"
		case has("tagging"):
			return "DeleteObjectTagging"
		}
		return "DeleteObject"
	case http.MethodPost:
		switch {
		case has("uploads"):
			return "CreateMultipartUpload"
		case has("uploadId"):
			return "CompleteMultipartUpload"
		case has("restore"):
			return "RestoreObject"
		}
	}
	return ""
}

type handler func(s *Service, w http.ResponseWriter, rq *req) error

var handlers map[string]handler

func init() {
	handlers = map[string]handler{
		"ListBucketMetricsConfigurations":             (*Service).metricsConfiguration,
		"GetBucketMetricsConfiguration":               (*Service).metricsConfiguration,
		"PutBucketMetricsConfiguration":               (*Service).metricsConfiguration,
		"DeleteBucketMetricsConfiguration":            (*Service).metricsConfiguration,
		"ListBucketIntelligentTieringConfigurations":  (*Service).intelligentTiering,
		"GetBucketIntelligentTieringConfiguration":    (*Service).intelligentTiering,
		"PutBucketIntelligentTieringConfiguration":    (*Service).intelligentTiering,
		"DeleteBucketIntelligentTieringConfiguration": (*Service).intelligentTiering,
		"ListBuckets":             (*Service).listBuckets,
		"CreateBucket":            (*Service).createBucket,
		"DeleteBucket":            (*Service).deleteBucket,
		"HeadBucket":              (*Service).headBucket,
		"GetBucketLocation":       (*Service).getBucketLocation,
		"GetBucketPolicyStatus":   (*Service).getBucketPolicyStatus,
		"ListObjects":             (*Service).listObjects,
		"ListObjectsV2":           (*Service).listObjectsV2,
		"ListObjectVersions":      (*Service).listObjectVersions,
		"DeleteObjects":           (*Service).deleteObjects,
		"PutObject":               (*Service).putObject,
		"GetObject":               (*Service).getObject,
		"HeadObject":              (*Service).getObject,
		"CopyObject":              (*Service).copyObject,
		"DeleteObject":            (*Service).deleteObject,
		"GetObjectTagging":        (*Service).getObjectTagging,
		"PutObjectTagging":        (*Service).putObjectTagging,
		"DeleteObjectTagging":     (*Service).deleteObjectTagging,
		"GetObjectAcl":            (*Service).getObjectAcl,
		"PutObjectAcl":            (*Service).putObjectAcl,
		"GetObjectAttributes":     (*Service).getObjectAttributes,
		"CreateMultipartUpload":   (*Service).createMultipartUpload,
		"UploadPart":              (*Service).uploadPart,
		"UploadPartCopy":          (*Service).uploadPart,
		"CompleteMultipartUpload": (*Service).completeMultipartUpload,
		"AbortMultipartUpload":    (*Service).abortMultipartUpload,
		"ListParts":               (*Service).listParts,
		"ListMultipartUploads":    (*Service).listMultipartUploads,
		"RestoreObject":           (*Service).restoreObject,
		"CreateSession":           (*Service).createSession,
		"ListDirectoryBuckets":    (*Service).listDirectoryBuckets,
	}
	for _, sub := range bucketSubresources {
		sub := sub
		handlers["GetBucket"+sub.name] = func(s *Service, w http.ResponseWriter, rq *req) error { return s.getBucketConfig(w, rq, sub) }
		handlers["PutBucket"+sub.name] = func(s *Service, w http.ResponseWriter, rq *req) error { return s.putBucketConfig(w, rq, sub) }
		handlers["DeleteBucket"+sub.name] = func(s *Service, w http.ResponseWriter, rq *req) error { return s.deleteBucketConfig(w, rq, sub) }
	}
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, controlPrefix) && r.Header.Get("X-Amz-Account-Id") != "" {
		s.serveControl(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/WriteGetObjectResponse" && r.Header.Get("X-Amz-Request-Token") != "" {
		s.writeGetObjectResponse(w, r)
		return
	}
	bucket, key := target(r)
	rq := &req{r: r, ctx: r.Context(), caller: protocol.CallerFrom(r.Context()), bucket: bucket, key: key, q: r.URL.Query()}
	if err := s.checkPresigned(rq); err != nil {
		writeError(w, r, err)
		return
	}
	if arn := s.localObjectLambda(rq); arn != "" {
		rq.bucket = arn
	}
	if strings.HasPrefix(rq.bucket, "arn:aws:s3-object-lambda:") {
		if err := s.serveObjectLambda(w, rq, rq.bucket); err != nil {
			writeError(w, r, err)
		}
		return
	}
	if err := s.routeMRAP(rq); err != nil {
		writeError(w, r, err)
		return
	}
	ap, err := s.requestAccessPoint(rq)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if ap != nil {
		// An access point with a VPC configuration answers only requests through a
		// VPC endpoint in that VPC.
		if ap.VPC != "" {
			if endpoint, ok := awslocal.VPCEndpointFrom(rq.ctx); !ok || endpoint.VPC != ap.VPC {
				writeError(w, r, s3Errorf(403, "AccessDenied", "Access Denied"))
				return
			}
		}
		rq.accessPoint, rq.bucket = ap, ap.Bucket
	}
	if r.Method == http.MethodOptions {
		s.preflight(w, rq)
		return
	}
	op := operation(r.Method, rq.bucket, rq.key, rq.q, r.Header)
	if ap != nil && rq.key == "" {
		switch op {
		case "HeadBucket", "ListObjects", "ListObjectsV2", "ListObjectVersions", "ListMultipartUploads", "DeleteObjects":
		default:
			writeError(w, r, s3Errorf(400, "InvalidRequest", "This operation is not supported on an access point."))
			return
		}
	}
	if isDirectoryBucketName(rq.bucket) {
		if directoryUnsupported(op) {
			writeError(w, r, directoryNotImplemented())
			return
		}
		if op == "ListObjectsV2" {
			if err := checkDirectoryList(rq.q.Get("prefix"), rq.q.Get("delimiter")); err != nil {
				writeError(w, r, err)
				return
			}
		}
	}
	h, ok := handlers[op]
	if !ok {
		name := op
		if name == "" {
			name = r.Method + " " + r.URL.Path
		}
		writeError(w, r, s3Errorf(501, "NotImplemented", "aws-local doesn't emulate S3 %s yet.", name))
		return
	}
	if err := authorizeRequest(op, rq); err != nil {
		writeError(w, r, err)
		return
	}
	s.addCORS(w, rq)
	w.Header().Set("x-amz-request-id", protocol.RequestID())
	w.Header().Set("x-amz-id-2", "aws-local")
	start := s.now()
	err = h(s, w, rq)
	if err != nil {
		writeError(w, r, err)
	}
	s.requestMetrics(rq, w, op, start, err)
}

// checkPresigned refuses an expired presigned URL, on the service clock.
// Signatures aren't checked.
func (s *Service) checkPresigned(rq *req) error {
	date, expires := rq.q.Get("X-Amz-Date"), rq.q.Get("X-Amz-Expires")
	if date == "" || expires == "" {
		return nil
	}
	t, err := time.Parse("20060102T150405Z", date)
	secs, err2 := strconv.Atoi(expires)
	if err != nil || err2 != nil {
		return s3Errorf(400, "AuthorizationQueryParametersError", "X-Amz-Date or X-Amz-Expires isn't valid.")
	}
	if s.now().After(t.Add(time.Duration(secs) * time.Second)) {
		return s3Errorf(403, "AccessDenied", "Request has expired")
	}
	return nil
}

// ownedBucket loads the bucket from the global S3 namespace.
func (s *Service) ownedBucket(rq *req) (*bucket, error) {
	return s.st.bucket(rq.ctx, s.st.db, rq.bucket)
}

// owner is the canonical user of an account, as S3 reports it.
type owner struct {
	ID          string `xml:"ID" json:"ID"`
	DisplayName string `xml:"DisplayName,omitempty" json:"DisplayName,omitempty"`
}

func ownerOf(account string) owner {
	sum := sha256.Sum256([]byte("aws-local/" + account))
	return owner{ID: hex.EncodeToString(sum[:]), DisplayName: "aws-local-" + account}
}

func readXML(r io.Reader, v any) error {
	data, err := io.ReadAll(io.LimitReader(r, 10<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return malformedXML()
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return malformedXML()
	}
	return nil
}

// httpDate is the format of Last-Modified and other date headers.
func httpDate(t time.Time) string { return t.UTC().Format(http.TimeFormat) }

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }

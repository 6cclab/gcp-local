package s3

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Express One Zone directory buckets. A directory bucket is named
// BASE--ZONEID--x-s3, lives in one Availability Zone, keeps objects in the
// EXPRESS_ONEZONE storage class, and is read and written with session
// credentials from CreateSession (the SDKs ask for them themselves). aws-local
// hands out the caller's own access key with a session token, and doesn't
// check the session's signature or expiry. Requests to a zonal endpoint host,
// BASE--ZONEID--x-s3.s3express-ZONEID.REGION.localhost, name the bucket.

const (
	directoryStorageClass = "EXPRESS_ONEZONE"
	directorySuffix       = "--x-s3"
	sessionLifetime       = 5 * time.Minute
)

var directoryName = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*[a-z0-9])--([a-z]+[0-9]+(?:-[a-z]+[0-9]+)?-az[0-9]+)--x-s3$`)

// parseDirectoryBucketName splits a directory bucket's name into its base name
// and the ID of its Availability Zone.
func parseDirectoryBucketName(name string) (base, zone string, ok bool) {
	m := directoryName.FindStringSubmatch(name)
	if m == nil || len(name) > 63 || len(m[1]) < 3 || strings.Contains(m[1], "--") {
		return "", "", false
	}
	return m[1], m[2], true
}

func isDirectoryBucketName(name string) bool {
	_, _, ok := parseDirectoryBucketName(name)
	return ok
}

// directoryHost is the bucket a zonal endpoint host names, or "".
func directoryHost(host string) string {
	i := strings.Index(host, directorySuffix+".")
	if i < 0 {
		return ""
	}
	name := host[:i+len(directorySuffix)]
	if isDirectoryBucketName(name) {
		return name
	}
	return ""
}

// checkDirectoryBucket validates a CreateBucket for a directory bucket.
func checkDirectoryBucket(name, zone, locationType, redundancy string) error {
	_, nameZone, ok := parseDirectoryBucketName(name)
	if !ok {
		return s3Errorf(400, "InvalidBucketName", "The specified bucket is not valid.")
	}
	if zone != "" && zone != nameZone {
		return invalidArgument("The Availability Zone ID in the bucket name, %s, must match the location, %s.", nameZone, zone)
	}
	if locationType != "" && locationType != "AvailabilityZone" && locationType != "LocalZone" {
		return invalidArgument("The location type %s isn't valid.", locationType)
	}
	if redundancy != "" && redundancy != "SingleAvailabilityZone" && redundancy != "SingleLocalZone" {
		return invalidArgument("The data redundancy %s isn't valid.", redundancy)
	}
	return nil
}

// directoryUnsupported lists what a directory bucket refuses.
func directoryUnsupported(op string) bool {
	switch op {
	case "ListObjects", "ListObjectVersions",
		"GetBucketVersioning", "PutBucketVersioning", "GetBucketAcl", "PutBucketAcl",
		"GetObjectAcl", "PutObjectAcl", "GetObjectTagging", "PutObjectTagging", "DeleteObjectTagging",
		"GetObjectRetention", "PutObjectRetention", "GetObjectLegalHold", "PutObjectLegalHold",
		"GetBucketLogging", "PutBucketLogging", "GetBucketNotificationConfiguration", "PutBucketNotificationConfiguration",
		"GetBucketReplication", "PutBucketReplication", "GetBucketWebsite", "PutBucketWebsite",
		"GetBucketAccelerateConfiguration", "PutBucketAccelerateConfiguration", "GetBucketRequestPayment", "PutBucketRequestPayment",
		"GetBucketTagging", "PutBucketTagging", "DeleteBucketTagging", "GetObjectLockConfiguration", "PutObjectLockConfiguration",
		"ListBucketIntelligentTieringConfigurations", "GetBucketIntelligentTieringConfiguration",
		"PutBucketIntelligentTieringConfiguration", "DeleteBucketIntelligentTieringConfiguration",
		"RestoreObject", "GetObjectAttributes":
		return true
	}
	return false
}

func directoryNotImplemented() *s3Error {
	return s3Errorf(501, "NotImplemented", "A header you provided implies functionality that is not implemented")
}

// checkDirectoryList applies the listing rules of directory buckets: the only
// delimiter is "/", and a prefix ends with it.
func checkDirectoryList(prefix, delimiter string) error {
	if delimiter != "" && delimiter != "/" {
		return invalidArgument("The delimiter must be /. Directory buckets don't support other delimiters.")
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		return invalidArgument("The prefix must end with /. Directory buckets only list prefixes that end with the delimiter.")
	}
	return nil
}

// checkDirectoryCopy refuses a copy between a directory bucket and a general
// purpose bucket.
func checkDirectoryCopy(source, destination string) error {
	if isDirectoryBucketName(source) != isDirectoryBucketName(destination) {
		return s3Errorf(400, "InvalidRequest", "Copying between a directory bucket and a general purpose bucket isn't supported.")
	}
	return nil
}

// directoryOperation is the operation IAM checks for a request to a
// directory bucket: session creation covers everything the session reads and
// writes, as in S3 Express One Zone.
func directoryOperation(op string) string {
	switch op {
	case "CreateBucket":
		return "CreateDirectoryBucket"
	case "DeleteBucket":
		return "DeleteDirectoryBucket"
	case "GetBucketPolicy", "PutBucketPolicy", "DeleteBucketPolicy":
		return op[:len(op)-len("BucketPolicy")] + "DirectoryBucketPolicy"
	}
	return "CreateSession"
}

type createSessionResult struct {
	XMLName     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CreateSessionResult"`
	Credentials struct {
		SessionToken    string
		SecretAccessKey string
		AccessKeyId     string
		Expiration      string
	}
}

func (s *Service) createSession(w http.ResponseWriter, rq *req) error {
	// The SDKs open a session before CreateBucket, too, when a custom
	// endpoint is set, so a name that could be a directory bucket gets one
	// whether or not the bucket exists yet.
	if !isDirectoryBucketName(rq.bucket) {
		return s3Errorf(400, "InvalidRequest", "CreateSession is only for directory buckets.")
	}
	if b, err := s.ownedBucket(rq); err == nil && !b.Directory {
		return s3Errorf(400, "InvalidRequest", "CreateSession is only for directory buckets.")
	}
	if mode := rq.r.Header.Get("X-Amz-Create-Session-Mode"); mode != "" && mode != "ReadOnly" && mode != "ReadWrite" {
		return invalidArgument("x-amz-create-session-mode must be ReadOnly or ReadWrite.")
	}
	token := make([]byte, 48)
	rand.Read(token)
	var out createSessionResult
	out.Credentials.SessionToken = base64.StdEncoding.EncodeToString(token)
	out.Credentials.AccessKeyId = rq.caller.AccessKey
	out.Credentials.SecretAccessKey = "aws-local-session"
	out.Credentials.Expiration = iso(s.now().Add(sessionLifetime))
	w.Header().Set("x-amz-server-side-encryption", "AES256")
	writeXML(w, 200, out)
	return nil
}

func (s *Service) listDirectoryBuckets(w http.ResponseWriter, rq *req) error {
	limit := 1000
	if raw := rq.q.Get("max-directory-buckets"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			return invalidArgument("max-directory-buckets must be a number from 1 to 1000.")
		}
		limit = n
	}
	rows, err := queryRows(rq.ctx, s.st.db, `SELECT name, region, created FROM s3_buckets
		WHERE account = ? AND kind = 'Directory' AND name > ? ORDER BY name LIMIT ?`,
		func(rows *sql.Rows) (bucketEntry, error) {
			var e bucketEntry
			var created int64
			err := rows.Scan(&e.Name, &e.BucketRegion, &created)
			e.CreationDate = isoMillis(created)
			return e, err
		}, rq.caller.Account, rq.q.Get("continuation-token"), limit+1)
	if err != nil {
		return err
	}
	out := struct {
		XMLName           xml.Name      `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyDirectoryBucketsResult"`
		Buckets           []bucketEntry `xml:"Buckets>Bucket"`
		ContinuationToken string        `xml:",omitempty"`
	}{}
	if len(rows) > limit {
		rows = rows[:limit]
		out.ContinuationToken = rows[limit-1].Name
	}
	out.Buckets = rows
	writeXML(w, 200, out)
	return nil
}

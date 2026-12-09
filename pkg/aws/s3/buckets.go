package s3

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// validBucketName applies S3's rules for new buckets: 3 to 63 lowercase
// letters, digits, dots and hyphens, starting and ending with a letter or
// digit, not an IP address, no ".." and none of the reserved prefixes and
// suffixes.
func validBucketName(name string) bool {
	if !bucketNamePattern.MatchString(name) || strings.Contains(name, "..") || net.ParseIP(name) != nil {
		return false
	}
	for _, p := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	for _, sfx := range []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3"} {
		if strings.HasSuffix(name, sfx) {
			return false
		}
	}
	return true
}

type bucketEntry struct {
	Name         string `xml:"Name" json:"Name"`
	CreationDate string `xml:"CreationDate" json:"CreationDate"`
	BucketRegion string `xml:"BucketRegion" json:"BucketRegion"`
}

type listBucketsResult struct {
	XMLName           xml.Name      `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult" json:"-"`
	Owner             owner         `xml:"Owner" json:"Owner"`
	Buckets           []bucketEntry `xml:"Buckets>Bucket" json:"Buckets"`
	ContinuationToken string        `xml:"ContinuationToken,omitempty" json:"ContinuationToken,omitempty"`
	Prefix            string        `xml:"Prefix,omitempty" json:"Prefix,omitempty"`
}

func (s *Service) bucketsOf(rq *req) (*listBucketsResult, error) {
	rows, err := s.st.db.QueryContext(rq.ctx, `SELECT name, region, created FROM s3_buckets WHERE account = ? AND kind = '' AND name LIKE ? || '%' ORDER BY name`,
		rq.caller.Account, rq.q.Get("prefix"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &listBucketsResult{Owner: ownerOf(rq.caller.Account), Buckets: []bucketEntry{}, Prefix: rq.q.Get("prefix")}
	for rows.Next() {
		var e bucketEntry
		var created int64
		if err := rows.Scan(&e.Name, &e.BucketRegion, &created); err != nil {
			return nil, err
		}
		e.CreationDate = isoMillis(created)
		out.Buckets = append(out.Buckets, e)
	}
	return out, rows.Err()
}

func (s *Service) listBuckets(w http.ResponseWriter, rq *req) error {
	out, err := s.bucketsOf(rq)
	if err != nil {
		return err
	}
	writeXML(w, 200, out)
	return nil
}

type createBucketConfiguration struct {
	LocationConstraint string `xml:"LocationConstraint"`
	Tags               []tag  `xml:"Tags>Tag"`
	// Location and Bucket describe a directory bucket.
	Location struct {
		Name string `xml:"Name"`
		Type string `xml:"Type"`
	} `xml:"Location"`
	Bucket struct {
		DataRedundancy string `xml:"DataRedundancy"`
		Type           string `xml:"Type"`
	} `xml:"Bucket"`
}

func (s *Service) createBucket(w http.ResponseWriter, rq *req) error {
	region := rq.caller.Region
	var tags []tag
	directory := false
	data, err := io.ReadAll(io.LimitReader(rq.r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) > 0 {
		var cfg createBucketConfiguration
		if err := xml.Unmarshal(data, &cfg); err != nil {
			return malformedXML()
		}
		if cfg.LocationConstraint != "" {
			region = cfg.LocationConstraint
		}
		if cfg.LocationConstraint == "EU" {
			region = "eu-west-1"
		}
		tags = cfg.Tags
		directory = cfg.Bucket.Type == "Directory"
		if directory {
			if err := checkDirectoryBucket(rq.bucket, cfg.Location.Name, cfg.Location.Type, cfg.Bucket.DataRedundancy); err != nil {
				return err
			}
		}
	}
	if !directory && !validBucketName(rq.bucket) {
		return s3Errorf(400, "InvalidBucketName", "The specified bucket is not valid.")
	}
	if !awslocal.ValidRegion(region) {
		return invalidArgument("%q isn't a region.", region)
	}
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if existing, err := s.st.bucket(rq.ctx, tx, rq.bucket); err == nil {
		if existing.Account != rq.caller.Account {
			return s3Errorf(409, "BucketAlreadyExists", "The requested bucket name is not available. The bucket namespace is shared by all users of the system. Please select a different name and try again.")
		}
		if existing.Region == "us-east-1" && region == "us-east-1" && !directory {
			// us-east-1 answers a repeated create of your own bucket with 200.
			w.Header().Set("Location", "/"+rq.bucket)
			w.WriteHeader(200)
			return nil
		}
		return s3Errorf(409, "BucketAlreadyOwnedByYou", "Your previous request to create the named bucket succeeded and you already own it.")
	}
	lock := strings.EqualFold(rq.r.Header.Get("X-Amz-Bucket-Object-Lock-Enabled"), "true")
	versioning := ""
	if lock {
		versioning = "Enabled" // object lock needs versioning, and turns it on
	}
	kind := ""
	if directory {
		kind, lock, versioning = "Directory", false, ""
	}
	if _, err := tx.ExecContext(rq.ctx, `INSERT INTO s3_buckets (name, account, region, created, versioning, object_lock, kind) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rq.bucket, rq.caller.Account, region, s.now().UnixMilli(), versioning, lock, kind); err != nil {
		return err
	}
	// New buckets have BucketOwnerEnforced unless the request says otherwise.
	// It's stored rather than assumed, so deleting it leaves none, as in S3.
	ownership := rq.r.Header.Get("X-Amz-Object-Ownership")
	if ownership == "" {
		ownership = "BucketOwnerEnforced"
	}
	body := []byte(`<OwnershipControls xmlns="` + XMLNS + `"><Rule><ObjectOwnership>` + xmlEscape(ownership) + `</ObjectOwnership></Rule></OwnershipControls>`)
	if err := s.st.setConfig(rq.ctx, tx, rq.bucket, "ownershipControls", body); err != nil {
		return err
	}
	if len(tags) > 0 {
		t := tagging{TagSet: tags}
		t.XMLName.Space = XMLNS
		data, err := xml.Marshal(t)
		if err != nil {
			return err
		}
		if err := s.st.setConfig(rq.ctx, tx, rq.bucket, "tagging", data); err != nil {
			return err
		}
	}
	if hasACL(rq.r) {
		if ownership == "BucketOwnerEnforced" && (rq.r.Header.Get("X-Amz-Acl") != "private" || hasGrantHeaders(rq.r)) {
			return s3Errorf(400, "InvalidBucketAclWithObjectOwnership", "Bucket cannot have ACLs set with ObjectOwnership's BucketOwnerEnforced setting")
		}
		acl, err := parseACL(rq.r, rq.caller.Account, rq.caller.Account, nil, true)
		if err != nil {
			return err
		}
		if err := s.st.setConfig(rq.ctx, tx, rq.bucket, "acl", acl); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.Header().Set("Location", "/"+rq.bucket)
	w.WriteHeader(200)
	return nil
}

func (s *Service) deleteBucket(w http.ResponseWriter, rq *req) error {
	tx, err := s.st.db.BeginTx(rq.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.st.bucket(rq.ctx, tx, rq.bucket); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(rq.ctx, `SELECT (SELECT COUNT(*) FROM s3_objects WHERE bucket = ?) + (SELECT COUNT(*) FROM s3_uploads WHERE bucket = ?)`, rq.bucket, rq.bucket).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		e := s3Errorf(409, "BucketNotEmpty", "The bucket you tried to delete is not empty")
		e.resource = map[string]string{"BucketName": rq.bucket}
		return e
	}
	if err := tx.QueryRowContext(rq.ctx, `SELECT COUNT(*) FROM s3_access_points WHERE bucket = ?`, rq.bucket).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return s3Errorf(409, "BucketHasAccessPointsAttached", "Delete the access points attached to this bucket before deleting the bucket.")
	}
	for _, q := range []string{`DELETE FROM s3_configs WHERE bucket = ?`, `DELETE FROM s3_buckets WHERE name = ?`} {
		if _, err := tx.ExecContext(rq.ctx, q, rq.bucket); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Service) headBucket(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	w.Header().Set("x-amz-bucket-region", b.Region)
	if _, zone, ok := parseDirectoryBucketName(b.Name); ok && b.Directory {
		w.Header().Set("x-amz-bucket-location-type", "AvailabilityZone")
		w.Header().Set("x-amz-bucket-location-name", zone)
	}
	w.WriteHeader(200)
	return nil
}

type locationConstraint struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
	Region  string   `xml:",chardata"`
}

func (s *Service) getBucketLocation(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	region := b.Region
	if region == "us-east-1" {
		region = "" // S3 reports us-east-1 as no constraint
	}
	writeXML(w, 200, locationConstraint{Region: region})
	return nil
}

func (s *Service) getBucketPolicyStatus(w http.ResponseWriter, rq *req) error {
	if _, err := s.ownedBucket(rq); err != nil {
		return err
	}
	writeRaw(w, []byte(`<PolicyStatus xmlns="`+XMLNS+`"><IsPublic>false</IsPublic></PolicyStatus>`))
	return nil
}

// subresource is a bucket setting stored as sent: GET returns the stored
// body, or the default (or the error) S3 gives when it isn't set.
type subresource struct {
	query   string // the query parameter that names it
	name    string // operation suffix: GetBucket<name>
	missing string // error code when unset; "" when the default applies
	json    bool   // the body is JSON (bucket policies), not XML
	def     func(b *bucket) []byte
}

var bucketSubresources = []subresource{
	{query: "tagging", name: "Tagging", missing: "NoSuchTagSet"},
	{query: "policy", name: "Policy", missing: "NoSuchBucketPolicy", json: true},
	{query: "cors", name: "Cors", missing: "NoSuchCORSConfiguration"},
	{query: "lifecycle", name: "LifecycleConfiguration", missing: "NoSuchLifecycleConfiguration"},
	{query: "website", name: "Website", missing: "NoSuchWebsiteConfiguration"},
	{query: "replication", name: "Replication", missing: "ReplicationConfigurationNotFoundError"},
	{query: "publicAccessBlock", name: "PublicAccessBlock", missing: "NoSuchPublicAccessBlockConfiguration"},
	{query: "encryption", name: "Encryption", def: func(*bucket) []byte {
		// Every bucket has SSE-S3 by default, and S3 reports it.
		return []byte(`<ServerSideEncryptionConfiguration xmlns="` + XMLNS + `"><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault><BucketKeyEnabled>false</BucketKeyEnabled></Rule></ServerSideEncryptionConfiguration>`)
	}},
	{query: "ownershipControls", name: "OwnershipControls", missing: "OwnershipControlsNotFoundError"},
	{query: "logging", name: "Logging", def: func(*bucket) []byte {
		return []byte(`<BucketLoggingStatus xmlns="` + XMLNS + `"/>`)
	}},
	{query: "accelerate", name: "AccelerateConfiguration", def: func(*bucket) []byte {
		return []byte(`<AccelerateConfiguration xmlns="` + XMLNS + `"/>`)
	}},
	{query: "requestPayment", name: "RequestPayment", def: func(*bucket) []byte {
		return []byte(`<RequestPaymentConfiguration xmlns="` + XMLNS + `"><Payer>BucketOwner</Payer></RequestPaymentConfiguration>`)
	}},
	{query: "notification", name: "NotificationConfiguration", def: func(*bucket) []byte {
		return []byte(`<NotificationConfiguration xmlns="` + XMLNS + `"/>`)
	}},
	{query: "acl", name: "Acl", def: func(b *bucket) []byte { return cannedACL(b.Account, "private") }},
	{query: "object-lock", name: "ObjectLockConfiguration", missing: "ObjectLockConfigurationNotFoundError", def: func(b *bucket) []byte {
		if !b.ObjectLock {
			return nil
		}
		return []byte(`<ObjectLockConfiguration xmlns="` + XMLNS + `"><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
	}},
	{query: "versioning", name: "Versioning"},
}

var missingMessages = map[string]string{
	"NoSuchTagSet":                          "The TagSet does not exist",
	"NoSuchBucketPolicy":                    "The bucket policy does not exist",
	"NoSuchCORSConfiguration":               "The CORS configuration does not exist",
	"NoSuchLifecycleConfiguration":          "The lifecycle configuration does not exist",
	"NoSuchWebsiteConfiguration":            "The specified bucket does not have a website configuration",
	"ReplicationConfigurationNotFoundError": "The replication configuration was not found",
	"NoSuchPublicAccessBlockConfiguration":  "The public access block configuration was not found",
	"ObjectLockConfigurationNotFoundError":  "Object Lock configuration does not exist for this bucket",
	"OwnershipControlsNotFoundError":        "The bucket ownership controls were not found",
}

func writeRaw(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(200)
	if !bytes.HasPrefix(body, []byte("<?xml")) {
		w.Write([]byte(xml.Header))
	}
	w.Write(body)
}

func (s *Service) getBucketConfig(w http.ResponseWriter, rq *req, sub subresource) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	if sub.query == "versioning" {
		status := ""
		if b.Versioning != "" {
			status = "<Status>" + b.Versioning + "</Status>"
		}
		writeRaw(w, []byte(`<VersioningConfiguration xmlns="`+XMLNS+`">`+status+`</VersioningConfiguration>`))
		return nil
	}
	body, ok, err := s.st.config(rq.ctx, s.st.db, rq.bucket, sub.query)
	if err != nil {
		return err
	}
	if sub.query == "acl" {
		ownership, err := s.objectOwnership(rq.ctx, rq.bucket)
		if err != nil {
			return err
		}
		if ownership == "BucketOwnerEnforced" {
			body, ok = cannedACL(b.Account, "private"), true
		}
	}
	if !ok && sub.def != nil {
		body = sub.def(b)
		ok = body != nil
	}
	if !ok {
		e := s3Errorf(404, sub.missing, "%s", missingMessages[sub.missing])
		e.resource = map[string]string{"BucketName": rq.bucket}
		return e
	}
	if sub.json {
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
		return nil
	}
	if sub.query == "lifecycle" {
		w.Header().Set(minSizeHeader, s.lifecycleMinSize(rq))
	}
	writeRaw(w, body)
	return nil
}

// minSizeHeader carries a lifecycle configuration's smallest object to
// transition. It isn't in the XML, so it's stored beside it.
const minSizeHeader = "x-amz-transition-default-minimum-object-size"

func (s *Service) lifecycleMinSize(rq *req) string {
	v, ok, _ := s.st.config(rq.ctx, s.st.db, rq.bucket, "lifecycle-min-size")
	if !ok {
		return "all_storage_classes_128K"
	}
	return string(v)
}

type versioningConfiguration struct {
	Status    string `xml:"Status"`
	MfaDelete string `xml:"MfaDelete"`
}

func (s *Service) putBucketConfig(w http.ResponseWriter, rq *req, sub subresource) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(bodyReader(rq.r), 10<<20))
	if err != nil {
		return err
	}
	switch {
	case sub.query == "versioning":
		var v versioningConfiguration
		if err := xml.Unmarshal(data, &v); err != nil {
			return malformedXML()
		}
		if v.Status != "Enabled" && v.Status != "Suspended" {
			return malformedXML()
		}
		if b.ObjectLock && v.Status == "Suspended" {
			return s3Errorf(409, "InvalidBucketState", "An Object Lock configuration is present on this bucket, so the versioning state cannot be changed.")
		}
		if _, err := s.st.db.ExecContext(rq.ctx, `UPDATE s3_buckets SET versioning = ? WHERE name = ?`, v.Status, rq.bucket); err != nil {
			return err
		}
		w.WriteHeader(200)
		return nil
	case sub.query == "acl":
		ownership, err := s.objectOwnership(rq.ctx, rq.bucket)
		if err != nil {
			return err
		}
		if ownership == "BucketOwnerEnforced" {
			return aclNotSupported()
		}
		data, err = parseACL(rq.r, b.Account, b.Account, data, true)
		if err != nil {
			return err
		}
		if err := s.checkPublicACL(rq, data); err != nil {
			return err
		}
	case sub.json:
		var v map[string]any
		if json.Unmarshal(data, &v) != nil {
			return s3Errorf(400, "MalformedPolicy", "Policies must be valid JSON and the first byte must be '{'")
		}
	default:
		if err := xml.Unmarshal(data, new(struct{})); err != nil {
			return malformedXML()
		}
	}
	if sub.query == "tagging" && protocol.HasAuthorizer(rq.ctx) {
		var input tagging
		if err := xml.Unmarshal(data, &input); err != nil {
			return malformedXML()
		}
		if err := authorizeTags(rq, "PutBucketTagging", input.TagSet); err != nil {
			return err
		}
	}
	if sub.query == "notification" {
		if err := s.checkNotification(rq, b, data); err != nil {
			return err
		}
	}
	if sub.query == "lifecycle" {
		return s.putLifecycle(w, rq, data)
	}
	if err := s.st.setConfig(rq.ctx, s.st.db, rq.bucket, sub.query, data); err != nil {
		return err
	}
	if sub.query == "policy" {
		w.WriteHeader(204)
		return nil
	}
	w.WriteHeader(200)
	return nil
}

func (s *Service) deleteBucketConfig(w http.ResponseWriter, rq *req, sub subresource) error {
	if _, err := s.ownedBucket(rq); err != nil {
		return err
	}
	if sub.query == "versioning" {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	if err := s.st.deleteConfig(rq.ctx, s.st.db, rq.bucket, sub.query); err != nil {
		return err
	}
	if sub.query == "lifecycle" {
		s.st.deleteConfig(rq.ctx, s.st.db, rq.bucket, "lifecycle-min-size")
	}
	w.WriteHeader(204)
	return nil
}

// bodyReader is a request body, decoding aws-chunked if it's used.
func bodyReader(r *http.Request) io.Reader {
	rd, _ := body(r)
	return rd
}

// cannedACL is the access control policy a canned ACL stands for.
func cannedACL(account, canned string) []byte {
	o := ownerOf(account)
	grant := func(grantee, perm string) string {
		return "<Grant>" + grantee + "<Permission>" + perm + "</Permission></Grant>"
	}
	ownerGrantee := `<Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="CanonicalUser"><ID>` + o.ID + `</ID><DisplayName>` + o.DisplayName + `</DisplayName></Grantee>`
	group := func(uri string) string {
		return `<Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group"><URI>` + uri + `</URI></Grantee>`
	}
	grants := grant(ownerGrantee, "FULL_CONTROL")
	switch canned {
	case "public-read":
		grants += grant(group("http://acs.amazonaws.com/groups/global/AllUsers"), "READ")
	case "public-read-write":
		grants += grant(group("http://acs.amazonaws.com/groups/global/AllUsers"), "READ") + grant(group("http://acs.amazonaws.com/groups/global/AllUsers"), "WRITE")
	case "authenticated-read":
		grants += grant(group("http://acs.amazonaws.com/groups/global/AuthenticatedUsers"), "READ")
	case "log-delivery-write":
		grants += grant(group("http://acs.amazonaws.com/groups/s3/LogDelivery"), "WRITE") + grant(group("http://acs.amazonaws.com/groups/s3/LogDelivery"), "READ_ACP")
	}
	return []byte(`<AccessControlPolicy xmlns="` + XMLNS + `"><Owner><ID>` + o.ID + `</ID><DisplayName>` + o.DisplayName + `</DisplayName></Owner><AccessControlList>` + grants + `</AccessControlList></AccessControlPolicy>`)
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// exists reports whether the bucket exists, for callers holding a transaction.
func bucketExists(rq *req, q *sql.Tx) bool {
	var one int
	return q.QueryRowContext(rq.ctx, `SELECT 1 FROM s3_buckets WHERE name = ?`, rq.bucket).Scan(&one) == nil
}

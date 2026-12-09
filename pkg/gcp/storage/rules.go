package storage

// Pure rules of the Cloud Storage API, kept free of I/O so they can be unit-tested.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// ---- Names ----

var bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*[a-z0-9]$`)

// validateBucketName applies GCS bucket naming rules
// (https://cloud.google.com/storage/docs/buckets#naming). Bucket names are also
// directory names, and these rules keep them inside the state directory.
func validateBucketName(name string) error {
	invalid := func(why string) error {
		return badRequest("invalid", fmt.Sprintf("Invalid bucket name: '%s'. %s", name, why))
	}
	const lengthRule = "Bucket names must contain 3-63 characters (up to 222 with dots)."
	if len(name) < 3 || len(name) > 222 {
		return invalid(lengthRule)
	}
	if !bucketNamePattern.MatchString(name) {
		return invalid("Bucket names can contain only lowercase letters, digits, dashes, underscores and dots, and must start and end with a letter or digit.")
	}
	if !strings.Contains(name, ".") && len(name) > 63 {
		return invalid(lengthRule)
	}
	for _, part := range strings.Split(name, ".") {
		if part == "" {
			return invalid("Bucket names can't contain '..'.")
		}
		if len(part) > 63 {
			return invalid("Each dot-separated part of a bucket name must be 63 characters or fewer.")
		}
	}
	if net.ParseIP(name) != nil {
		return invalid("Bucket names can't be IP addresses.")
	}
	if strings.HasPrefix(name, "goog") || strings.Contains(name, "google") {
		return invalid("Bucket names can't start with 'goog' or contain 'google'.")
	}
	return nil
}

// validateObjectName applies GCS object naming rules
// (https://cloud.google.com/storage/docs/objects#naming). Object names never reach
// the filesystem (blobs are stored by generation), so '/', '..' segments and the
// like are fine.
func validateObjectName(name string) error {
	switch {
	case name == "":
		return badRequest("required", "Required parameter: object name.")
	case len(name) > 1024:
		return badRequest("invalid", "Object names must be at most 1024 bytes.")
	case !utf8.ValidString(name):
		return badRequest("invalid", "Object names must be valid UTF-8.")
	case strings.ContainsAny(name, "\r\n"):
		return badRequest("invalid", "Object names can't contain carriage return or line feed characters.")
	case name == "." || name == "..":
		return badRequest("invalid", "Object names can't be '.' or '..'.")
	case strings.HasPrefix(name, ".well-known/acme-challenge/"):
		return badRequest("invalid", "Object names can't start with '.well-known/acme-challenge/'.")
	}
	return nil
}

// ---- Listing ----

// listEntry is one listable item: a bucket or object name, plus the generation
// when listing object versions (0 otherwise).
type listEntry struct {
	Name       string
	Generation int64
}

type listQuery struct {
	Prefix                   string
	Delimiter                string
	StartOffset              string // inclusive
	EndOffset                string // exclusive
	PageToken                string
	MaxResults               int
	IncludeTrailingDelimiter bool
}

// pageCursor marks the last entry a page emitted. Prefix is set when that entry
// opened a delimiter group, so the next page skips the rest of the group.
type pageCursor struct {
	Name       string `json:"n"`
	Generation int64  `json:"g,omitempty"`
	Prefix     string `json:"p,omitempty"`
}

const defaultMaxResults = 1000

// listPage returns one page of entries, which must be sorted by name then
// generation: indexes of the entries listed as items, the delimiter groups
// ("prefixes"), and the next page's token ("" on the last page). Items and
// prefixes both count toward MaxResults, as in GCS.
//
// Names sharing a prefix are contiguous in sorted order, so every group emitted on
// an earlier page lies before the cursor except possibly the last, which the
// cursor's Prefix covers.
func listPage(entries []listEntry, q listQuery) (items []int, prefixes []string, nextToken string, err error) {
	var after *pageCursor
	if q.PageToken != "" {
		raw, decErr := base64.RawURLEncoding.DecodeString(q.PageToken)
		var c pageCursor
		if decErr != nil || json.Unmarshal(raw, &c) != nil {
			return nil, nil, "", badRequest("invalid", "Invalid page token.")
		}
		after = &c
	}
	max := q.MaxResults
	if max <= 0 || max > defaultMaxResults {
		max = defaultMaxResults
	}

	var cursor pageCursor
	lastGroup := ""
	count := 0
	for i, e := range entries {
		if !strings.HasPrefix(e.Name, q.Prefix) ||
			(q.StartOffset != "" && e.Name < q.StartOffset) ||
			(q.EndOffset != "" && e.Name >= q.EndOffset) {
			continue
		}
		if after != nil {
			if after.Prefix != "" && strings.HasPrefix(e.Name, after.Prefix) {
				continue
			}
			if e.Name < after.Name || (e.Name == after.Name && e.Generation <= after.Generation) {
				continue
			}
		}

		group, isItem := "", true
		if q.Delimiter != "" {
			rest := e.Name[len(q.Prefix):]
			if j := strings.Index(rest, q.Delimiter); j >= 0 {
				group = q.Prefix + rest[:j+len(q.Delimiter)]
				// With includeTrailingDelimiter, an object named exactly like its
				// group ("dir/") is listed as an item too.
				isItem = q.IncludeTrailingDelimiter && e.Name == group
			}
		}
		newGroup := group != "" && group != lastGroup
		if !isItem && !newGroup {
			continue
		}

		if count >= max {
			return items, prefixes, encodeCursor(cursor), nil
		}
		cursor = pageCursor{Name: e.Name, Generation: e.Generation}
		if newGroup {
			lastGroup = group
			prefixes = append(prefixes, group)
			cursor.Prefix = group
			count++
		}
		if isItem {
			items = append(items, i)
			count++
		}
	}
	return items, prefixes, "", nil
}

func encodeCursor(c pageCursor) string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// ---- Upload Content-Range ----

// uploadRange is a parsed resumable-upload Content-Range header:
// "bytes 0-99/*" (a chunk, total unknown), "bytes 0-99/100" (the final chunk),
// "bytes */100" (finalize with no data), "bytes */*" (status query), or
// "bytes 0-*/*" (the rest of the object, however long the body is: the
// Node.js client's single-request upload).
type uploadRange struct {
	HasData     bool
	First, Last int64 // Last is -1 when ToEnd
	ToEnd       bool  // the body runs to the end of the object
	Total       int64 // -1 when unknown
}

func parseUploadRange(header string) (uploadRange, error) {
	bad := func() (uploadRange, error) {
		return uploadRange{}, badRequest("invalid", fmt.Sprintf("Invalid Content-Range header: %q.", header))
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes ")
	if !ok {
		return bad()
	}
	span, total, ok := strings.Cut(spec, "/")
	if !ok {
		return bad()
	}
	r := uploadRange{Total: -1}
	if total != "*" {
		n, err := strconv.ParseInt(total, 10, 64)
		if err != nil || n < 0 {
			return bad()
		}
		r.Total = n
	}
	if span == "*" {
		return r, nil
	}
	first, last, ok := strings.Cut(span, "-")
	if !ok {
		return bad()
	}
	if last == "*" {
		var err error
		r.First, err = strconv.ParseInt(first, 10, 64)
		if err != nil || r.First < 0 || (r.Total >= 0 && r.First > r.Total) {
			return bad()
		}
		r.HasData, r.ToEnd, r.Last = true, true, -1
		return r, nil
	}
	var err1, err2 error
	r.First, err1 = strconv.ParseInt(first, 10, 64)
	r.Last, err2 = strconv.ParseInt(last, 10, 64)
	if err1 != nil || err2 != nil || r.First < 0 || r.Last < r.First || (r.Total >= 0 && r.Last >= r.Total) {
		return bad()
	}
	r.HasData = true
	return r, nil
}

// ---- Preconditions ----

// conditions are the generation/metageneration preconditions a request can carry
// (ifGenerationMatch and friends). nil means "not set".
type conditions struct {
	IfGenerationMatch        *int64
	IfGenerationNotMatch     *int64
	IfMetagenerationMatch    *int64
	IfMetagenerationNotMatch *int64

	// OverrideUnlockedRetention is the overrideUnlockedRetention parameter of
	// an object patch: it lets the patch remove, reduce or lock an Unlocked
	// object retention.
	OverrideUnlockedRetention bool
}

func (c conditions) empty() bool {
	return c.IfGenerationMatch == nil && c.IfGenerationNotMatch == nil &&
		c.IfMetagenerationMatch == nil && c.IfMetagenerationNotMatch == nil
}

// check evaluates the preconditions against the current live object (exists=false
// when there is none, which counts as generation 0). A failed "match" is 412. A
// failed "not match" is 304 on reads and 412 on writes, as in GCS.
func (c conditions) check(exists bool, generation, metageneration int64, read bool) error {
	if !exists {
		generation, metageneration = 0, 0
	}
	if c.IfGenerationMatch != nil && *c.IfGenerationMatch != generation {
		return preconditionFailed()
	}
	if c.IfMetagenerationMatch != nil && (!exists || *c.IfMetagenerationMatch != metageneration) {
		return preconditionFailed()
	}
	notMatchFailed := (c.IfGenerationNotMatch != nil && *c.IfGenerationNotMatch == generation) ||
		(c.IfMetagenerationNotMatch != nil && exists && *c.IfMetagenerationNotMatch == metageneration)
	if notMatchFailed {
		if read {
			return notModified()
		}
		return preconditionFailed()
	}
	return nil
}

// parseConditions reads the JSON API's precondition query parameters. prefix
// selects the source-object variants on rewrite ("ifSource").
func parseConditions(q url.Values, prefix string) (conditions, error) {
	var c conditions
	c.OverrideUnlockedRetention = prefix == "if" && q.Get("overrideUnlockedRetention") == "true"
	fields := []struct {
		name string
		dst  **int64
	}{
		{prefix + "GenerationMatch", &c.IfGenerationMatch},
		{prefix + "GenerationNotMatch", &c.IfGenerationNotMatch},
		{prefix + "MetagenerationMatch", &c.IfMetagenerationMatch},
		{prefix + "MetagenerationNotMatch", &c.IfMetagenerationNotMatch},
	}
	for _, f := range fields {
		v := q.Get(f.name)
		if v == "" {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return c, badRequest("invalid", fmt.Sprintf("Invalid value for %s: %q.", f.name, v))
		}
		*f.dst = &n
	}
	return c, nil
}

// ---- Signed URLs ----

const v4DateFormat = "20060102T150405Z"

// signedURLExpiry reads the expiry from a V4 (X-Goog-Date + X-Goog-Expires) or V2
// (Expires, with GoogleAccessId or Signature) signed URL. signed is false when the
// query isn't a signed URL. The signature itself is not checked: gcp-local has
// no credentials to check it against.
func signedURLExpiry(q url.Values) (expires time.Time, signed bool, err error) {
	if date := q.Get("X-Goog-Date"); date != "" || q.Get("X-Goog-Signature") != "" {
		start, perr := time.Parse(v4DateFormat, date)
		secs, serr := strconv.ParseInt(q.Get("X-Goog-Expires"), 10, 64)
		if perr != nil || serr != nil || secs < 1 || secs > 7*24*3600 {
			return time.Time{}, true, badRequest("invalid", "Invalid X-Goog-Date or X-Goog-Expires in the signed URL.")
		}
		return start.Add(time.Duration(secs) * time.Second), true, nil
	}
	if q.Get("GoogleAccessId") != "" || q.Get("Signature") != "" {
		secs, perr := strconv.ParseInt(q.Get("Expires"), 10, 64)
		if perr != nil {
			return time.Time{}, true, badRequest("invalid", "Invalid Expires in the signed URL.")
		}
		return time.Unix(secs, 0), true, nil
	}
	return time.Time{}, false, nil
}

// ---- ACLs ----

// ACLRule is one access control entry. Entries are stored and returned, not
// enforced: gcp-local has no auth.
type ACLRule struct {
	Entity string `json:"entity"`
	Role   string `json:"role"`
}

// projectNumber is the shared gcp-local project number.
var projectNumber = gcplocal.ProjectNumber

// predefinedBucketACL expands a bucket predefinedAcl value.
// "" means the GCS default, projectPrivate.
func predefinedBucketACL(name, projectNum string) ([]ACLRule, error) {
	owners := ACLRule{"project-owners-" + projectNum, "OWNER"}
	switch name {
	case "", "projectPrivate":
		return []ACLRule{owners, {"project-editors-" + projectNum, "OWNER"}, {"project-viewers-" + projectNum, "READER"}}, nil
	case "private":
		return []ACLRule{owners}, nil
	case "publicRead":
		return []ACLRule{owners, {"allUsers", "READER"}}, nil
	case "publicReadWrite":
		return []ACLRule{owners, {"allUsers", "WRITER"}}, nil
	case "authenticatedRead":
		return []ACLRule{owners, {"allAuthenticatedUsers", "READER"}}, nil
	}
	return nil, badRequest("invalid", fmt.Sprintf("Invalid predefinedAcl value: %q.", name))
}

// predefinedObjectACL expands an object predefinedAcl (or a bucket's
// predefinedDefaultObjectAcl). There is no authenticated caller to own the object,
// so the project owners stand in for the object owner.
func predefinedObjectACL(name, projectNum string) ([]ACLRule, error) {
	owners := ACLRule{"project-owners-" + projectNum, "OWNER"}
	switch name {
	case "", "projectPrivate":
		return []ACLRule{owners, {"project-editors-" + projectNum, "OWNER"}, {"project-viewers-" + projectNum, "READER"}}, nil
	case "private", "bucketOwnerFullControl":
		return []ACLRule{owners}, nil
	case "bucketOwnerRead":
		return []ACLRule{owners}, nil
	case "publicRead":
		return []ACLRule{owners, {"allUsers", "READER"}}, nil
	case "authenticatedRead":
		return []ACLRule{owners, {"allAuthenticatedUsers", "READER"}}, nil
	}
	return nil, badRequest("invalid", fmt.Sprintf("Invalid predefinedAcl value: %q.", name))
}

// validateRole checks an ACL role; WRITER exists only on buckets.
func validateRole(role string, bucketScope bool) error {
	switch role {
	case "OWNER", "READER":
		return nil
	case "WRITER":
		if bucketScope {
			return nil
		}
	}
	return badRequest("invalid", fmt.Sprintf("Invalid ACL role: %q.", role))
}

// ---- Fields gcp-local stores without modelling ----

// Fields of a bucket or object that gcp-local doesn't model (lifecycle, cors,
// website, logging, customTime, …) are stored as sent and returned unchanged,
// so tools that write them, like Terraform, read back what they wrote.
// Server-managed fields are never taken from the client.
var (
	bucketModeled = fieldSet("name", "location", "storageClass", "versioning", "labels", "iamConfiguration", "acl", "defaultObjectAcl")
	bucketManaged = fieldSet("kind", "id", "selfLink", "projectNumber", "timeCreated", "updated", "metageneration",
		"etag", "locationType", "owner", "generation", "satisfiesPZS", "satisfiesPZI", "softDeleteTime", "hardDeleteTime")
	objectModeled = fieldSet("name", "bucket", "contentType", "contentEncoding", "contentDisposition", "contentLanguage",
		"cacheControl", "metadata", "acl", "crc32c", "md5Hash")
	objectManaged = fieldSet("kind", "id", "selfLink", "mediaLink", "generation", "metageneration", "size", "etag",
		"timeCreated", "updated", "timeStorageClassUpdated", "timeDeleted", "owner", "componentCount",
		"softDeleteTime", "hardDeleteTime", "restoreToken", "retentionExpirationTime", "kmsKeyName", "customerEncryption", blobEncryption, autoclassAccess)
)

func fieldSet(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// extraFields returns the fields of a request body that are neither modelled
// nor server-managed. Null values are kept: in a patch they delete the field.
func extraFields(body map[string]json.RawMessage, modeled, managed map[string]bool) map[string]json.RawMessage {
	var extra map[string]json.RawMessage
	for k, v := range body {
		if modeled[k] || managed[k] {
			continue
		}
		if extra == nil {
			extra = map[string]json.RawMessage{}
		}
		extra[k] = v
	}
	return extra
}

// mergeExtra applies a patch of extra fields: a null value deletes the field.
func mergeExtra(base, patch map[string]json.RawMessage) map[string]json.RawMessage {
	if len(patch) == 0 {
		return base
	}
	out := make(map[string]json.RawMessage, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		if string(v) == "null" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// withExtra marshals a resource and adds the extra fields it doesn't already have.
func withExtra(resource any, extra map[string]json.RawMessage) ([]byte, error) {
	data, err := json.Marshal(resource)
	if err != nil || len(extra) == 0 {
		return data, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if _, set := m[k]; !set && string(v) != "null" {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

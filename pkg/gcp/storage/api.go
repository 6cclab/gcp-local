package storage

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Handler returns the HTTP handler for the Cloud Storage API:
//
//	/storage/v1/...           JSON API
//	/upload/storage/v1/...    media, multipart and resumable uploads
//	/download/storage/v1/...  media downloads
//	/{bucket}/{object}        XML-API object paths (client reads, signed URLs)
func (s *Service) Handler() http.Handler {
	control := s.controlHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/google.storage.control.v2.") || strings.HasPrefix(r.URL.Path, "/v2/projects/") {
			control.ServeHTTP(w, r)
			return
		}
		s.serveHTTP(w, r)
	})
}

const maxJSONBody = 10 << 20

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	route := func(prefix string, serve func(http.ResponseWriter, *http.Request, []string) error) bool {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok {
			return false
		}
		segs, err := splitPath(rest)
		if err == nil {
			err = serve(w, r, segs)
		}
		if err != nil {
			writeJSONError(w, err)
		}
		return true
	}
	switch {
	case strings.HasPrefix(path, "/v1/projects/") && strings.Contains(path, "/reportConfigs") && route("/v1/", s.serveInventory):
	case route("/storage/v1/", s.serveJSON):
	case route("/upload/storage/v1/", s.serveUpload):
	case route("/download/storage/v1/", s.serveDownload):
	default:
		if err := s.serveXML(w, r, path); err != nil {
			writeXMLError(w, r, err)
		}
	}
}

// splitPath splits an escaped path into unescaped segments, so "%2F" inside an
// object name stays part of that segment.
func splitPath(escaped string) ([]string, error) {
	parts := strings.Split(strings.TrimSuffix(escaped, "/"), "/")
	for i, p := range parts {
		u, err := url.PathUnescape(p)
		if err != nil {
			return nil, badRequest("invalid", fmt.Sprintf("Invalid path segment %q.", p))
		}
		parts[i] = u
	}
	return parts, nil
}

func match(segs []string, pattern ...string) bool {
	if len(segs) != len(pattern) {
		return false
	}
	for i, p := range pattern {
		if p != "*" && segs[i] != p {
			return false
		}
	}
	return true
}

func methodNotAllowed() error {
	return &apiError{Code: http.StatusMethodNotAllowed, Reason: "methodNotAllowed", Message: "Method not allowed."}
}

func notImplemented(what string) error {
	return &apiError{Code: http.StatusNotImplemented, Reason: "notImplemented", Message: what + " isn't supported by gcp-local."}
}

// ---- JSON API ----

func (s *Service) serveJSON(w http.ResponseWriter, r *http.Request, segs []string) error {
	q := r.URL.Query()
	base := baseURL(r)
	switch {
	case match(segs, "b"):
		switch r.Method {
		case http.MethodGet:
			return s.listBuckets(w, q, base)
		case http.MethodPost:
			return s.insertBucket(w, r, q, base)
		}
	case match(segs, "b", "*", "restore"):
		if r.Method != http.MethodPost {
			return methodNotAllowed()
		}
		gen, err := int64Param(q, "generation")
		if err != nil {
			return err
		}
		b, err := s.softBucket(segs[1], gen, true)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderBucket(b, base, q.Get("projection") != "noAcl"))
	case match(segs, "b", "*", "o", "bulkRestore") && r.Method == http.MethodPost:
		return s.startBulkRestore(w, r, segs[1])
	case match(segs, "b", "*", "operations"), match(segs, "b", "*", "operations", "*"), match(segs, "b", "*", "operations", "*", "cancel"):
		return s.serveBucketOperations(w, r, segs[1], segs[3:])
	case match(segs, "b", "*"):
		return s.serveBucket(w, r, segs[1], q, base)
	case len(segs) >= 3 && segs[0] == "b" && segs[2] == "folders":
		return s.serveFolders(w, r, segs[1], segs[3:])
	case len(segs) >= 3 && segs[0] == "b" && segs[2] == "anywhereCaches":
		return s.serveCaches(w, r, segs[1], segs[3:])
	case match(segs, "b", "*", "acl"), match(segs, "b", "*", "acl", "*"):
		return s.serveACL(w, r, aclTarget{Scope: "bucket", Bucket: segs[1]}, segs[3:], base)
	case match(segs, "b", "*", "defaultObjectAcl"), match(segs, "b", "*", "defaultObjectAcl", "*"):
		return s.serveACL(w, r, aclTarget{Scope: "default", Bucket: segs[1]}, segs[3:], base)
	case match(segs, "b", "*", "lockRetentionPolicy"):
		if r.Method != http.MethodPost {
			return methodNotAllowed()
		}
		conds, err := parseConditions(q, "if")
		if err != nil {
			return err
		}
		b, err := s.LockRetentionPolicy(segs[1], conds.IfMetagenerationMatch)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderBucket(b, base, q.Get("projection") == "full"))
	case match(segs, "b", "*", "iam"):
		return s.serveIAM(w, r, segs[1], false)
	case match(segs, "b", "*", "iam", "testPermissions"):
		return s.serveIAM(w, r, segs[1], true)
	case match(segs, "b", "*", "o"):
		switch r.Method {
		case http.MethodGet:
			return s.listObjects(w, segs[1], q, base)
		case http.MethodPost:
			return badRequest("invalid", "Upload object data to /upload/storage/v1/b/{bucket}/o.")
		}
	case match(segs, "b", "*", "o", "*"):
		return s.serveObject(w, r, segs[1], segs[3], q, base)
	case match(segs, "b", "*", "o", "*", "restore"):
		if r.Method != http.MethodPost {
			return methodNotAllowed()
		}
		conds, err := parseConditions(q, "if")
		if err != nil {
			return err
		}
		gen, err := int64Param(q, "generation")
		if err != nil {
			return err
		}
		if gen == 0 {
			return badRequest("required", "Required parameter: generation")
		}
		o, err := s.RestoreObject(segs[1], segs[3], gen, conds, q.Get("copySourceAcl") == "true")
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderObject(o, base, q.Get("projection") == "full"))
	case match(segs, "b", "*", "o", "*", "acl"), match(segs, "b", "*", "o", "*", "acl", "*"):
		gen, err := int64Param(q, "generation")
		if err != nil {
			return err
		}
		return s.serveACL(w, r, aclTarget{Scope: "object", Bucket: segs[1], Object: segs[3], Generation: gen}, segs[5:], base)
	case match(segs, "b", "*", "o", "*", "rewriteTo", "b", "*", "o", "*"),
		match(segs, "b", "*", "o", "*", "copyTo", "b", "*", "o", "*"):
		if r.Method != http.MethodPost {
			return methodNotAllowed()
		}
		return s.copyObject(w, r, segs, q, base)
	case match(segs, "b", "*", "o", "*", "compose"):
		return s.composeObject(w, r, segs[1], segs[3])
	case match(segs, "b", "*", "notificationConfigs"), match(segs, "b", "*", "notificationConfigs", "*"):
		return s.serveNotifications(w, r, segs[1], segs[3:], base)
	case match(segs, "projects", "*", "serviceAccount"):
		if r.Method != http.MethodGet {
			return methodNotAllowed()
		}
		// The service agent that publishes notifications. IaC grants it
		// pubsub.publisher on notification topics.
		return writeJSON(w, http.StatusOK, map[string]string{
			"kind":          "storage#serviceAccount",
			"email_address": "service-" + projectNumber(segs[1]) + "@gs-project-accounts.iam.gserviceaccount.com",
		})
	default:
		return notFound("Not found.")
	}
	return methodNotAllowed()
}

// -- notification configs --

func (s *Service) serveNotifications(w http.ResponseWriter, r *http.Request, bucket string, rest []string, base string) error {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		list, err := s.ListNotifications(bucket)
		if err != nil {
			return err
		}
		items := make([]Notification, len(list))
		for i, n := range list {
			items[i] = n.render(base, bucket)
		}
		return writeJSON(w, http.StatusOK, map[string]any{"kind": "storage#notifications", "items": items})
	case len(rest) == 0 && r.Method == http.MethodPost:
		var n Notification
		if err := decodeJSON(r, &n); err != nil {
			return err
		}
		created, err := s.InsertNotification(bucket, n)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, created.render(base, bucket))
	case len(rest) == 1 && r.Method == http.MethodGet:
		n, err := s.GetNotification(bucket, rest[0])
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, n.render(base, bucket))
	case len(rest) == 1 && r.Method == http.MethodDelete:
		if err := s.DeleteNotification(bucket, rest[0]); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return methodNotAllowed()
}

// -- buckets --

func (s *Service) listBuckets(w http.ResponseWriter, q url.Values, base string) error {
	project := q.Get("project")
	if project == "" {
		return badRequest("required", "Required parameter: project")
	}
	var buckets []*bucketRecord
	var err error
	if q.Get("softDeleted") == "true" {
		buckets, err = s.listSoftBuckets(project)
	} else {
		buckets, err = s.ListBuckets(project)
	}
	if err != nil {
		return err
	}
	entries := make([]listEntry, len(buckets))
	for i, b := range buckets {
		entries[i] = listEntry{Name: b.Name}
		if b.SoftDeleted.Valid {
			entries[i].Generation = b.Generation
		}
	}
	max, err := intParam(q, "maxResults")
	if err != nil {
		return err
	}
	idx, _, next, err := listPage(entries, listQuery{Prefix: q.Get("prefix"), PageToken: q.Get("pageToken"), MaxResults: max})
	if err != nil {
		return err
	}
	items := make([]bucketResource, len(idx))
	for i, j := range idx {
		items[i] = renderBucket(buckets[j], base, false)
	}
	return writeJSON(w, http.StatusOK, struct {
		Kind          string           `json:"kind"`
		Items         []bucketResource `json:"items,omitempty"`
		NextPageToken string           `json:"nextPageToken,omitempty"`
	}{"storage#buckets", items, next})
}

func (s *Service) insertBucket(w http.ResponseWriter, r *http.Request, q url.Values, base string) error {
	var body struct {
		Name         string            `json:"name"`
		Location     string            `json:"location"`
		StorageClass string            `json:"storageClass"`
		Labels       map[string]string `json:"labels"`
		Versioning   *struct {
			Enabled bool `json:"enabled"`
		} `json:"versioning"`
		IAMConfiguration json.RawMessage `json:"iamConfiguration"`
	}
	fields, err := decodeJSONFields(r, &body)
	if err != nil {
		return err
	}
	extra := extraFields(fields, bucketModeled, bucketManaged)
	if q.Get("enableObjectRetention") == "true" {
		extra = mergeExtra(extra, map[string]json.RawMessage{"objectRetention": json.RawMessage(`{"mode":"Enabled"}`)})
	}
	in := bucketInsert{
		Extra:                      extra,
		Name:                       body.Name,
		Location:                   body.Location,
		StorageClass:               body.StorageClass,
		Labels:                     body.Labels,
		Versioning:                 body.Versioning != nil && body.Versioning.Enabled,
		IAMConfiguration:           body.IAMConfiguration,
		PredefinedACL:              q.Get("predefinedAcl"),
		PredefinedDefaultObjectACL: q.Get("predefinedDefaultObjectAcl"),
	}
	b, err := s.InsertBucket(q.Get("project"), in)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, renderBucket(b, base, q.Get("projection") == "full"))
}

func (s *Service) serveBucket(w http.ResponseWriter, r *http.Request, name string, q url.Values, base string) error {
	conds, err := parseConditions(q, "if")
	if err != nil {
		return err
	}
	full := q.Get("projection") == "full"
	switch r.Method {
	case http.MethodGet:
		var b *bucketRecord
		if q.Get("softDeleted") == "true" {
			gen, parseErr := int64Param(q, "generation")
			if parseErr != nil {
				return parseErr
			}
			b, err = s.softBucket(name, gen, false)
		} else {
			b, err = s.GetBucket(name, conds)
		}
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderBucket(b, base, full))
	case http.MethodPatch, http.MethodPut:
		p, err := decodeBucketPatch(r)
		if err != nil {
			return err
		}
		b, err := s.PatchBucket(name, p, conds)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderBucket(b, base, full))
	case http.MethodDelete:
		if err := s.DeleteBucket(name, conds); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return methodNotAllowed()
}

func decodeBucketPatch(r *http.Request) (bucketPatch, error) {
	var fields map[string]json.RawMessage
	if err := decodeJSON(r, &fields); err != nil {
		return bucketPatch{}, err
	}
	p := bucketPatch{Extra: extraFields(fields, bucketModeled, bucketManaged)}
	if raw, ok := fields["versioning"]; ok {
		var v *struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return p, badRequest("invalid", "Invalid versioning.")
		}
		enabled := v != nil && v.Enabled
		p.Versioning = &enabled
	}
	if raw, ok := fields["storageClass"]; ok {
		var sc string
		if err := json.Unmarshal(raw, &sc); err != nil || sc == "" {
			return p, badRequest("invalid", "Invalid storageClass.")
		}
		p.StorageClass = &sc
	}
	if raw, ok := fields["labels"]; ok {
		if string(raw) == "null" {
			p.ClearLabels = true
		} else if err := json.Unmarshal(raw, &p.Labels); err != nil {
			return p, badRequest("invalid", "Invalid labels.")
		}
	}
	if raw, ok := fields["iamConfiguration"]; ok && string(raw) != "null" {
		p.IAMConfiguration = raw
	}
	for key, dst := range map[string]*[]ACLRule{"acl": &p.ACL, "defaultObjectAcl": &p.DefaultObjectACL} {
		if raw, ok := fields[key]; ok && string(raw) != "null" {
			*dst = []ACLRule{}
			if err := json.Unmarshal(raw, dst); err != nil {
				return p, badRequest("invalid", fmt.Sprintf("Invalid %s.", key))
			}
		}
	}
	return p, nil
}

// -- objects --

func (s *Service) listObjects(w http.ResponseWriter, bucket string, q url.Values, base string) error {
	versions := q.Get("versions") == "true"
	lq := listQuery{
		Prefix:                   q.Get("prefix"),
		Delimiter:                q.Get("delimiter"),
		StartOffset:              q.Get("startOffset"),
		EndOffset:                q.Get("endOffset"),
		PageToken:                q.Get("pageToken"),
		IncludeTrailingDelimiter: q.Get("includeTrailingDelimiter") == "true",
	}
	if q.Get("matchGlob") != "" {
		return notImplemented("matchGlob")
	}
	var err error
	if lq.MaxResults, err = intParam(q, "maxResults"); err != nil {
		return err
	}
	var objects []*objectRecord
	var err2 error
	if q.Get("softDeleted") == "true" {
		versions = true // every soft-deleted generation is listed
		objects, err2 = s.ListSoftDeleted(bucket, lq.Prefix)
	} else {
		objects, err2 = s.ListObjects(bucket, lq.Prefix, versions)
	}
	if err2 != nil {
		return err2
	}
	entries := make([]listEntry, len(objects))
	for i, o := range objects {
		entries[i] = listEntry{Name: o.Name}
		if versions {
			entries[i].Generation = o.Generation
		}
	}
	idx, prefixes, next, err := listPage(entries, lq)
	if err != nil {
		return err
	}
	items := make([]objectResource, len(idx))
	for i, j := range idx {
		items[i] = renderObject(objects[j], base, false)
	}
	return writeJSON(w, http.StatusOK, struct {
		Kind          string           `json:"kind"`
		Items         []objectResource `json:"items,omitempty"`
		Prefixes      []string         `json:"prefixes,omitempty"`
		NextPageToken string           `json:"nextPageToken,omitempty"`
	}{"storage#objects", items, prefixes, next})
}

func (s *Service) serveObject(w http.ResponseWriter, r *http.Request, bucket, name string, q url.Values, base string) error {
	conds, err := parseConditions(q, "if")
	if err != nil {
		return err
	}
	gen, err := int64Param(q, "generation")
	if err != nil {
		return err
	}
	full := q.Get("projection") == "full"
	switch r.Method {
	case http.MethodGet:
		if q.Get("alt") == "media" {
			return s.serveMedia(w, r, bucket, name, gen, conds)
		}
		var o *objectRecord
		if q.Get("softDeleted") == "true" {
			o, err = s.GetSoftDeletedObject(bucket, name, gen)
		} else {
			o, err = s.GetObject(bucket, name, gen, conds)
		}
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderObject(o, base, full))
	case http.MethodPatch, http.MethodPut:
		p, err := decodeObjectPatch(r, false)
		if err != nil {
			return err
		}
		o, err := s.PatchObject(bucket, name, gen, p, conds)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderObject(o, base, full))
	case http.MethodDelete:
		if err := s.DeleteObject(bucket, name, gen, conds); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return methodNotAllowed()
}

// decodeObjectPatch reads the writable fields of an object resource. A null
// string field clears it. With replaceMetadata (rewrite and copy), a metadata
// map in the body replaces the source's metadata instead of merging into it.
func decodeObjectPatch(r *http.Request, replaceMetadata bool) (objectPatch, error) {
	var fields map[string]json.RawMessage
	if err := decodeJSON(r, &fields); err != nil {
		return objectPatch{}, err
	}
	p := objectPatch{Extra: extraFields(fields, objectModeled, objectManaged)}
	strField := func(key string, dst **string) error {
		raw, ok := fields[key]
		if !ok {
			return nil
		}
		v := ""
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &v); err != nil {
				return badRequest("invalid", fmt.Sprintf("Invalid %s.", key))
			}
		}
		*dst = &v
		return nil
	}
	for key, dst := range map[string]**string{
		"contentType":        &p.ContentType,
		"contentEncoding":    &p.ContentEncoding,
		"contentDisposition": &p.ContentDisposition,
		"contentLanguage":    &p.ContentLanguage,
		"cacheControl":       &p.CacheControl,
	} {
		if err := strField(key, dst); err != nil {
			return p, err
		}
	}
	if raw, ok := fields["metadata"]; ok {
		if string(raw) == "null" || replaceMetadata {
			p.ClearMetadata = true
		}
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &p.Metadata); err != nil {
				return p, badRequest("invalid", "Invalid metadata.")
			}
		}
	}
	if raw, ok := fields["acl"]; ok && string(raw) != "null" {
		p.ACL = []ACLRule{}
		if err := json.Unmarshal(raw, &p.ACL); err != nil {
			return p, badRequest("invalid", "Invalid acl.")
		}
	}
	return p, nil
}

// copyObject serves rewriteTo (which the Go client's Copier uses) and copyTo.
// Rewrites always finish in one call.
func (s *Service) copyObject(w http.ResponseWriter, r *http.Request, segs []string, q url.Values, base string) error {
	srcBucket, srcName, op, dstBucket, dstName := segs[1], segs[3], segs[4], segs[6], segs[8]
	srcConds, err := parseConditions(q, "ifSource")
	if err != nil {
		return err
	}
	dstConds, err := parseConditions(q, "if")
	if err != nil {
		return err
	}
	srcGen, err := int64Param(q, "sourceGeneration")
	if err != nil {
		return err
	}
	patch, err := decodeObjectPatch(r, true)
	if err != nil {
		return err
	}
	dst := objectWrite{Bucket: dstBucket, Name: dstName, Conds: dstConds, PredefinedACL: q.Get("destinationPredefinedAcl"),
		KMSKeyName: q.Get("destinationKmsKeyName")}
	if err := setEncryption(&dst, r); err != nil {
		return err
	}
	if dst.CopySourceKey, err = parseCustomerKey(r.Header, "copy-source-"); err != nil {
		return err
	}
	o, err := s.CopyObject(srcBucket, srcName, srcGen, srcConds, dst, patch)
	if err != nil {
		return err
	}
	if patch.ACL != nil {
		if o, err = s.PatchObject(o.Bucket, o.Name, o.Generation, objectPatch{ACL: patch.ACL}, conditions{}); err != nil {
			return err
		}
	}
	res := renderObject(o, base, q.Get("projection") == "full")
	if op == "copyTo" {
		return writeJSON(w, http.StatusOK, res)
	}
	size := strconv.FormatInt(o.Size, 10)
	return writeJSON(w, http.StatusOK, struct {
		Kind                string         `json:"kind"`
		TotalBytesRewritten string         `json:"totalBytesRewritten"`
		ObjectSize          string         `json:"objectSize"`
		Done                bool           `json:"done"`
		Resource            objectResource `json:"resource"`
	}{"storage#rewriteResponse", size, size, true, res})
}

// -- ACLs --

func (s *Service) serveACL(w http.ResponseWriter, r *http.Request, t aclTarget, rest []string, base string) error {
	if len(rest) == 0 {
		switch r.Method {
		case http.MethodGet:
			rules, gen, err := s.ListACL(t)
			if err != nil {
				return err
			}
			items := make([]aclResource, len(rules))
			for i, rule := range rules {
				items[i] = renderACL(t, gen, rule, base)
			}
			kind := "storage#objectAccessControls"
			if t.Scope == "bucket" {
				kind = "storage#bucketAccessControls"
			}
			return writeJSON(w, http.StatusOK, struct {
				Kind  string        `json:"kind"`
				Items []aclResource `json:"items"`
			}{kind, items})
		case http.MethodPost:
			var rule ACLRule
			if err := decodeJSON(r, &rule); err != nil {
				return err
			}
			rule, gen, err := s.SetACL(t, rule)
			if err != nil {
				return err
			}
			return writeJSON(w, http.StatusOK, renderACL(t, gen, rule, base))
		}
		return methodNotAllowed()
	}

	entity := rest[0]
	switch r.Method {
	case http.MethodGet:
		rule, gen, err := s.GetACL(t, entity)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderACL(t, gen, rule, base))
	case http.MethodPut, http.MethodPatch:
		var rule ACLRule
		if err := decodeJSON(r, &rule); err != nil {
			return err
		}
		rule.Entity = entity
		rule, gen, err := s.SetACL(t, rule)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, renderACL(t, gen, rule, base))
	case http.MethodDelete:
		if err := s.DeleteACL(t, entity); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return methodNotAllowed()
}

// ---- Downloads ----

func (s *Service) serveDownload(w http.ResponseWriter, r *http.Request, segs []string) error {
	if !match(segs, "b", "*", "o", "*") {
		return notFound("Not found.")
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return methodNotAllowed()
	}
	q := r.URL.Query()
	conds, err := parseConditions(q, "if")
	if err != nil {
		return err
	}
	gen, err := int64Param(q, "generation")
	if err != nil {
		return err
	}
	return s.serveMedia(w, r, segs[1], segs[3], gen, conds)
}

// serveMedia writes object data with the headers GCS sends on downloads. Range
// requests and HEAD are handled by http.ServeContent.
func (s *Service) serveMedia(w http.ResponseWriter, r *http.Request, bucket, name string, gen int64, conds conditions) error {
	key, err := parseCustomerKey(r.Header, "")
	if err != nil {
		return err
	}
	o, f, err := s.OpenObject(bucket, name, gen, conds, key)
	if err != nil {
		return err
	}
	defer f.Close()
	h := w.Header()
	ct := o.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("ETag", fmt.Sprintf("%q", fmt.Sprintf("%x", o.MD5)))
	h.Set("X-Goog-Generation", strconv.FormatInt(o.Generation, 10))
	h.Set("X-Goog-Metageneration", strconv.FormatInt(o.Metageneration, 10))
	hash := "crc32c=" + encodeCRC32C(o.CRC32C)
	if _, composed := o.Extra["componentCount"]; !composed {
		hash += ",md5=" + base64.StdEncoding.EncodeToString(o.MD5)
	}
	h.Set("X-Goog-Hash", hash)
	h.Set("X-Goog-Stored-Content-Length", strconv.FormatInt(o.Size, 10))
	h.Set("X-Goog-Stored-Content-Encoding", firstNonEmpty(o.ContentEncoding, "identity"))
	var class string
	json.Unmarshal(o.Extra["storageClass"], &class)
	h.Set("X-Goog-Storage-Class", firstNonEmpty(class, "STANDARD"))
	for header, v := range map[string]string{
		"Content-Encoding":    o.ContentEncoding,
		"Content-Disposition": o.ContentDisposition,
		"Content-Language":    o.ContentLanguage,
		"Cache-Control":       o.CacheControl,
	} {
		if v != "" {
			h.Set(header, v)
		}
	}
	if key != nil {
		h.Set("Cache-Control", "private, max-age=0")
		h.Set("X-Goog-Encryption-Algorithm", "AES256")
		h.Set("X-Goog-Encryption-Key-Sha256", key.SHA256)
	}
	for k, v := range o.Metadata {
		h.Set("X-Goog-Meta-"+k, v)
	}
	http.ServeContent(w, r, "", o.Updated, f)
	return nil
}

// ---- Uploads ----

// objectMetaJSON is the object resource sent with multipart and resumable uploads.
type objectMetaJSON struct {
	Name               string            `json:"name"`
	ContentType        string            `json:"contentType"`
	ContentEncoding    string            `json:"contentEncoding"`
	ContentDisposition string            `json:"contentDisposition"`
	ContentLanguage    string            `json:"contentLanguage"`
	CacheControl       string            `json:"cacheControl"`
	Metadata           map[string]string `json:"metadata"`
	CRC32C             string            `json:"crc32c"`
	MD5Hash            string            `json:"md5Hash,omitempty"`
	KMSKeyName         string            `json:"kmsKeyName"`

	extra map[string]json.RawMessage // unmodelled fields, from decodeObjectMeta
}

// decodeObjectMeta reads an upload's object resource; empty data means none.
func decodeObjectMeta(data []byte) (objectMetaJSON, error) {
	var m objectMetaJSON
	if len(bytes.TrimSpace(data)) == 0 {
		return m, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || json.Unmarshal(data, &fields) != nil {
		return m, badRequest("parseError", "The object metadata isn't valid JSON.")
	}
	m.extra = extraFields(fields, objectModeled, objectManaged)
	return m, nil
}

func (m objectMetaJSON) write(bucket string, q url.Values) (objectWrite, error) {
	w := objectWrite{
		Bucket: bucket,
		Name:   firstNonEmpty(q.Get("name"), m.Name),
		Attrs: objectAttrs{
			ContentType:        m.ContentType,
			ContentEncoding:    firstNonEmpty(q.Get("contentEncoding"), m.ContentEncoding),
			ContentDisposition: m.ContentDisposition,
			ContentLanguage:    m.ContentLanguage,
			CacheControl:       m.CacheControl,
			Metadata:           m.Metadata,
			Extra:              mergeExtra(nil, m.extra),
		},
		PredefinedACL: q.Get("predefinedAcl"),
		KMSKeyName:    firstNonEmpty(q.Get("kmsKeyName"), m.KMSKeyName),
	}
	var err error
	if w.Conds, err = parseConditions(q, "if"); err != nil {
		return w, err
	}
	if m.CRC32C != "" {
		c, err := decodeCRC32C(m.CRC32C)
		if err != nil {
			return w, err
		}
		w.WantCRC32C = &c
	}
	if m.MD5Hash != "" {
		if w.WantMD5, err = base64.StdEncoding.DecodeString(m.MD5Hash); err != nil {
			return w, badRequest("invalid", "Invalid md5Hash.")
		}
	}
	return w, nil
}

func decodeCRC32C(s string) (uint32, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != 4 {
		return 0, badRequest("invalid", fmt.Sprintf("Invalid crc32c %q.", s))
	}
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]), nil
}

func (s *Service) serveUpload(w http.ResponseWriter, r *http.Request, segs []string) error {
	if !match(segs, "b", "*", "o") {
		return notFound("Not found.")
	}
	bucket, q := segs[1], r.URL.Query()

	if id := q.Get("upload_id"); id != "" {
		switch r.Method {
		case http.MethodPut, http.MethodPost:
			return s.uploadChunk(w, r, id)
		case http.MethodDelete:
			if err := s.CancelUpload(id); err != nil {
				return err
			}
			w.WriteHeader(499) // what GCS answers to a cancelled resumable upload
			return nil
		}
		return methodNotAllowed()
	}
	if r.Method != http.MethodPost {
		return methodNotAllowed()
	}

	var obj *objectRecord
	switch q.Get("uploadType") {
	case "media":
		ow, err := objectMetaJSON{ContentType: r.Header.Get("Content-Type")}.write(bucket, q)
		if err != nil {
			return err
		}
		if err := setEncryption(&ow, r); err != nil {
			return err
		}
		if obj, err = s.PutObject(ow, r.Body); err != nil {
			return err
		}
	case "multipart":
		var err error
		if obj, err = s.multipartUpload(r, bucket, q); err != nil {
			return err
		}
	case "resumable":
		data, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBody))
		if err != nil {
			return err
		}
		meta, err := decodeObjectMeta(data)
		if err != nil {
			return err
		}
		meta.ContentType = firstNonEmpty(r.Header.Get("X-Upload-Content-Type"), meta.ContentType)
		ow, err := meta.write(bucket, q)
		if err != nil {
			return err
		}
		if err := setEncryption(&ow, r); err != nil {
			return err
		}
		id, err := s.StartUpload(ow)
		if err != nil {
			return err
		}
		loc := baseURL(r) + "/upload/storage/v1/b/" + url.PathEscape(bucket) + "/o?" +
			url.Values{"uploadType": {"resumable"}, "upload_id": {id}}.Encode()
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusOK)
		return nil
	default:
		return badRequest("invalid", fmt.Sprintf("Unsupported uploadType %q: use media, multipart or resumable.", q.Get("uploadType")))
	}
	return writeJSON(w, http.StatusOK, renderObject(obj, baseURL(r), q.Get("projection") == "full"))
}

// multipartUpload handles uploadType=multipart: a multipart/related body whose
// first part is the object resource (JSON) and whose second part is the data.
func (s *Service) multipartUpload(r *http.Request, bucket string, q url.Values) (*objectRecord, error) {
	mr, meta, err := readMultipartMetadata(r, r.Body)
	if err != nil {
		return nil, err
	}
	dataPart, err := mr.NextPart()
	if err != nil {
		return nil, badRequest("invalid", "Multipart upload is missing its data part.")
	}
	meta.ContentType = firstNonEmpty(meta.ContentType, dataPart.Header.Get("Content-Type"))
	ow, err := meta.write(bucket, q)
	if err != nil {
		return nil, err
	}
	if err := setEncryption(&ow, r); err != nil {
		return nil, err
	}
	return s.PutObject(ow, dataPart)
}

func readMultipartMetadata(r *http.Request, body io.Reader) (*multipart.Reader, objectMetaJSON, error) {
	contentType := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		// gcloud's multipart uploader sometimes single-quotes the boundary.
		if base, quoted, ok := strings.Cut(contentType, "; boundary='"); ok {
			if boundary, ok := strings.CutSuffix(quoted, "'"); ok && !strings.ContainsAny(boundary, "'\r\n") {
				mediaType, params, err = mime.ParseMediaType(base + "; boundary=" + strconv.Quote(boundary))
			}
		}
	}
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return nil, objectMetaJSON{}, badRequest("invalid", "Multipart uploads need a multipart/related Content-Type with a boundary.")
	}
	mr := multipart.NewReader(body, params["boundary"])
	metaPart, err := mr.NextPart()
	if err != nil {
		return nil, objectMetaJSON{}, badRequest("invalid", "Multipart upload is missing its metadata part.")
	}
	data, err := io.ReadAll(io.LimitReader(metaPart, maxJSONBody))
	if err != nil {
		return nil, objectMetaJSON{}, err
	}
	meta, err := decodeObjectMeta(data)
	if err != nil {
		return nil, objectMetaJSON{}, err
	}
	return mr, meta, nil
}

// UploadObjectName reads metadata when an upload names its object in the
// body. It restores the bytes it read so the upload can still stream.
func UploadObjectName(r *http.Request) string {
	if name := r.URL.Query().Get("name"); name != "" {
		return name
	}
	if r.Body == nil {
		return ""
	}
	var prefix bytes.Buffer
	body := io.TeeReader(r.Body, &prefix)
	var meta objectMetaJSON
	switch r.URL.Query().Get("uploadType") {
	case "multipart":
		_, meta, _ = readMultipartMetadata(r, body)
	case "resumable":
		data, err := io.ReadAll(io.LimitReader(body, maxJSONBody))
		if err == nil {
			meta, _ = decodeObjectMeta(data)
		}
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(&prefix, r.Body), r.Body}
	return meta.Name
}

func (s *Service) uploadChunk(w http.ResponseWriter, r *http.Request, id string) error {
	header := r.Header.Get("Content-Range")
	var rng uploadRange
	switch {
	case header != "":
		var err error
		if rng, err = parseUploadRange(header); err != nil {
			return err
		}
	case r.ContentLength > 0: // the whole object in one request
		rng = uploadRange{HasData: true, First: 0, Last: r.ContentLength - 1, Total: r.ContentLength}
	default:
		rng = uploadRange{Total: 0}
	}
	var finalCRC *uint32
	for _, spec := range strings.Split(r.Header.Get("X-Goog-Hash"), ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(spec), "crc32c="); ok {
			c, err := decodeCRC32C(v)
			if err != nil {
				return err
			}
			finalCRC = &c
		}
	}

	progress, err := s.UploadChunk(id, rng, r.Body, finalCRC)
	if err != nil {
		return err
	}
	if progress.Object != nil {
		return writeJSON(w, http.StatusOK, renderObject(progress.Object, baseURL(r), false))
	}
	// Incomplete. GCS answers 308 with the received range; clients that send
	// X-GUploader-No-308 (the Go client) get 200 with an override header instead.
	if progress.Received > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", progress.Received-1))
	}
	if r.Header.Get("X-GUploader-No-308") == "yes" {
		w.Header().Set("X-Http-Status-Code-Override", "308")
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusPermanentRedirect)
	}
	return nil
}

// ---- XML API (object paths only) ----

// xmlPredefinedACL maps the XML API's x-goog-acl values to JSON predefinedAcl names.
var xmlPredefinedACL = map[string]string{
	"private":                   "private",
	"project-private":           "projectPrivate",
	"public-read":               "publicRead",
	"authenticated-read":        "authenticatedRead",
	"bucket-owner-read":         "bucketOwnerRead",
	"bucket-owner-full-control": "bucketOwnerFullControl",
}

func (s *Service) serveXML(w http.ResponseWriter, r *http.Request, escapedPath string) error {
	bucketPart, objectPart, _ := strings.Cut(strings.TrimPrefix(escapedPath, "/"), "/")
	bucket, err1 := url.PathUnescape(bucketPart)
	name, err2 := url.PathUnescape(objectPart)
	if err1 != nil || err2 != nil {
		return badRequest("invalid", "Invalid path.")
	}
	if bucket == "" || name == "" {
		return notImplemented("Listing through the XML API")
	}

	q := r.URL.Query()
	if expires, signed, err := signedURLExpiry(q); err != nil {
		return err
	} else if signed && !s.now().Before(expires) {
		return signedURLExpired()
	}
	conds, err := xmlConditions(r.Header)
	if err != nil {
		return err
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		gen, err := int64Param(q, "generation")
		if err != nil {
			return err
		}
		return s.serveMedia(w, r, bucket, name, gen, conds)
	case http.MethodPut:
		ow := objectWrite{Bucket: bucket, Name: name, Conds: conds, Attrs: objectAttrs{
			ContentType:        r.Header.Get("Content-Type"),
			ContentEncoding:    r.Header.Get("Content-Encoding"),
			ContentDisposition: r.Header.Get("Content-Disposition"),
			ContentLanguage:    r.Header.Get("Content-Language"),
			CacheControl:       r.Header.Get("Cache-Control"),
		}}
		for k, v := range r.Header {
			if meta, ok := strings.CutPrefix(k, "X-Goog-Meta-"); ok && len(v) > 0 {
				if ow.Attrs.Metadata == nil {
					ow.Attrs.Metadata = map[string]string{}
				}
				ow.Attrs.Metadata[strings.ToLower(meta)] = v[0]
			}
		}
		if acl := r.Header.Get("X-Goog-Acl"); acl != "" {
			var ok bool
			if ow.PredefinedACL, ok = xmlPredefinedACL[acl]; !ok {
				return badRequest("invalid", fmt.Sprintf("Invalid x-goog-acl value %q.", acl))
			}
		}
		ow.KMSKeyName = r.Header.Get("X-Goog-Encryption-Kms-Key-Name")
		if err := setEncryption(&ow, r); err != nil {
			return err
		}
		o, err := s.PutObject(ow, r.Body)
		if err != nil {
			return err
		}
		w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprintf("%x", o.MD5)))
		w.Header().Set("X-Goog-Generation", strconv.FormatInt(o.Generation, 10))
		if ow.customerKey != nil {
			w.Header().Set("X-Goog-Encryption-Algorithm", "AES256")
			w.Header().Set("X-Goog-Encryption-Key-Sha256", ow.customerKey.SHA256)
		}
		w.Header().Set("X-Goog-Metageneration", strconv.FormatInt(o.Metageneration, 10))
		w.Header().Set("X-Goog-Hash", "crc32c="+encodeCRC32C(o.CRC32C)+",md5="+base64.StdEncoding.EncodeToString(o.MD5))
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodDelete:
		gen, err := int64Param(q, "generation")
		if err != nil {
			return err
		}
		if err := s.DeleteObject(bucket, name, gen, conds); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return methodNotAllowed()
}

// xmlConditions reads the XML API's precondition headers.
func xmlConditions(h http.Header) (conditions, error) {
	q := url.Values{}
	for header, param := range map[string]string{
		"X-Goog-If-Generation-Match":     "ifGenerationMatch",
		"X-Goog-If-Metageneration-Match": "ifMetagenerationMatch",
	} {
		if v := h.Get(header); v != "" {
			q.Set(param, v)
		}
	}
	return parseConditions(q, "if")
}

// ---- Rendering ----

const timeFormat = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timeFormat) }

// baseURL is the scheme and host the client used, for selfLink, mediaLink and
// upload session URLs. gcp-local serves plain HTTP only.
func baseURL(r *http.Request) string { return "http://" + r.Host }

type bucketResource struct {
	Generation       string            `json:"generation"`
	SoftDeleteTime   string            `json:"softDeleteTime,omitempty"`
	HardDeleteTime   string            `json:"hardDeleteTime,omitempty"`
	Kind             string            `json:"kind"`
	ID               string            `json:"id"`
	SelfLink         string            `json:"selfLink"`
	ProjectNumber    string            `json:"projectNumber"`
	Name             string            `json:"name"`
	TimeCreated      string            `json:"timeCreated"`
	Updated          string            `json:"updated"`
	Metageneration   string            `json:"metageneration"`
	Location         string            `json:"location"`
	LocationType     string            `json:"locationType"`
	StorageClass     string            `json:"storageClass"`
	Etag             string            `json:"etag"`
	Versioning       versioningJSON    `json:"versioning"`
	Labels           map[string]string `json:"labels,omitempty"`
	IAMConfiguration json.RawMessage   `json:"iamConfiguration"`
	ACL              []aclResource     `json:"acl,omitempty"`
	DefaultObjectACL []aclResource     `json:"defaultObjectAcl,omitempty"`

	extra map[string]json.RawMessage // stored unmodelled fields
}

// MarshalJSON adds the stored unmodelled fields to the bucket resource.
func (b bucketResource) MarshalJSON() ([]byte, error) {
	type plain bucketResource
	return withExtra(plain(b), b.extra)
}

type versioningJSON struct {
	Enabled bool `json:"enabled"`
}

var defaultIAMConfiguration = json.RawMessage(`{"bucketPolicyOnly":{"enabled":false},"uniformBucketLevelAccess":{"enabled":false},"publicAccessPrevention":"inherited"}`)

func renderBucket(b *bucketRecord, base string, full bool) bucketResource {
	locationType := "region"
	switch b.Location {
	case "US", "EU", "ASIA":
		locationType = "multi-region"
	}
	res := bucketResource{
		Generation:       strconv.FormatInt(b.Generation, 10),
		Kind:             "storage#bucket",
		ID:               b.Name,
		SelfLink:         base + "/storage/v1/b/" + url.PathEscape(b.Name),
		ProjectNumber:    projectNumber(b.Project),
		Name:             b.Name,
		TimeCreated:      formatTime(b.Created),
		Updated:          formatTime(b.Updated),
		Metageneration:   strconv.FormatInt(b.Metageneration, 10),
		Location:         b.Location,
		LocationType:     locationType,
		StorageClass:     b.StorageClass,
		Etag:             etag(b.Metageneration),
		Versioning:       versioningJSON{b.Versioning},
		Labels:           b.Labels,
		IAMConfiguration: b.IAMConfiguration,
		extra:            renderBucketFields(b.Extra, b.Created),
	}
	if res.IAMConfiguration == nil {
		res.IAMConfiguration = defaultIAMConfiguration
	}
	if full {
		for _, r := range b.ACL {
			res.ACL = append(res.ACL, renderACL(aclTarget{Scope: "bucket", Bucket: b.Name}, 0, r, base))
		}
		for _, r := range b.DefaultObjectACL {
			res.DefaultObjectACL = append(res.DefaultObjectACL, renderACL(aclTarget{Scope: "default", Bucket: b.Name}, 0, r, base))
		}
	}
	if b.SoftDeleted.Valid {
		res.SoftDeleteTime = formatTime(fromMicros(b.SoftDeleted.Int64))
		res.HardDeleteTime = formatTime(fromMicros(b.HardDelete.Int64))
	}
	return res
}

type objectResource struct {
	Kind                    string            `json:"kind"`
	ID                      string            `json:"id"`
	SelfLink                string            `json:"selfLink"`
	MediaLink               string            `json:"mediaLink"`
	Name                    string            `json:"name"`
	Bucket                  string            `json:"bucket"`
	Generation              string            `json:"generation"`
	Metageneration          string            `json:"metageneration"`
	ContentType             string            `json:"contentType,omitempty"`
	ContentEncoding         string            `json:"contentEncoding,omitempty"`
	ContentDisposition      string            `json:"contentDisposition,omitempty"`
	ContentLanguage         string            `json:"contentLanguage,omitempty"`
	CacheControl            string            `json:"cacheControl,omitempty"`
	Size                    string            `json:"size"`
	MD5Hash                 string            `json:"md5Hash,omitempty"`
	CRC32C                  string            `json:"crc32c"`
	Etag                    string            `json:"etag"`
	TimeCreated             string            `json:"timeCreated"`
	Updated                 string            `json:"updated"`
	TimeStorageClassUpdated string            `json:"timeStorageClassUpdated"`
	TimeDeleted             string            `json:"timeDeleted,omitempty"`
	SoftDeleteTime          string            `json:"softDeleteTime,omitempty"`
	HardDeleteTime          string            `json:"hardDeleteTime,omitempty"`
	RetentionExpirationTime string            `json:"retentionExpirationTime,omitempty"`
	Metadata                map[string]string `json:"metadata,omitempty"`
	ACL                     []aclResource     `json:"acl,omitempty"`

	extra map[string]json.RawMessage // stored unmodelled fields, plus storageClass
}

// MarshalJSON adds the stored unmodelled fields to the object resource.
func (o objectResource) MarshalJSON() ([]byte, error) {
	type plain objectResource
	return withExtra(plain(o), o.extra)
}

func renderObject(o *objectRecord, base string, full bool) objectResource {
	gen := strconv.FormatInt(o.Generation, 10)
	path := "/b/" + url.PathEscape(o.Bucket) + "/o/" + url.PathEscape(o.Name)
	res := objectResource{
		Kind:                    "storage#object",
		ID:                      o.Bucket + "/" + o.Name + "/" + gen,
		SelfLink:                base + "/storage/v1" + path,
		MediaLink:               base + "/download/storage/v1" + path + "?generation=" + gen + "&alt=media",
		Name:                    o.Name,
		Bucket:                  o.Bucket,
		Generation:              gen,
		Metageneration:          strconv.FormatInt(o.Metageneration, 10),
		ContentType:             o.ContentType,
		ContentEncoding:         o.ContentEncoding,
		ContentDisposition:      o.ContentDisposition,
		ContentLanguage:         o.ContentLanguage,
		CacheControl:            o.CacheControl,
		Size:                    strconv.FormatInt(o.Size, 10),
		MD5Hash:                 base64.StdEncoding.EncodeToString(o.MD5),
		CRC32C:                  encodeCRC32C(o.CRC32C),
		Etag:                    etag(o.Generation, o.Metageneration),
		TimeCreated:             formatTime(o.Created),
		Updated:                 formatTime(o.Updated),
		TimeStorageClassUpdated: formatTime(o.Created),
		Metadata:                o.Metadata,
	}
	if _, composed := o.Extra["componentCount"]; composed {
		res.MD5Hash = ""
	}
	res.extra = mergeExtra(map[string]json.RawMessage{"storageClass": json.RawMessage(`"STANDARD"`)}, o.Extra)
	delete(res.extra, blobEncryption)
	delete(res.extra, autoclassAccess)
	json.Unmarshal(res.extra["timeStorageClassUpdated"], &res.TimeStorageClassUpdated)
	if len(res.Metadata) == 0 {
		res.Metadata = nil
	}
	if o.Deleted != nil {
		res.TimeDeleted = formatTime(*o.Deleted)
	}
	for src, dst := range map[*time.Time]*string{o.SoftDeleted: &res.SoftDeleteTime, o.HardDelete: &res.HardDeleteTime, o.RetentionExpires: &res.RetentionExpirationTime} {
		if src != nil {
			*dst = formatTime(*src)
		}
	}
	if full {
		for _, r := range o.ACL {
			res.ACL = append(res.ACL, renderACL(aclTarget{Scope: "object", Bucket: o.Bucket, Object: o.Name}, o.Generation, r, base))
		}
	}
	return res
}

type aclResource struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	SelfLink   string `json:"selfLink"`
	Bucket     string `json:"bucket"`
	Object     string `json:"object,omitempty"`
	Generation string `json:"generation,omitempty"`
	Entity     string `json:"entity"`
	Role       string `json:"role"`
	Etag       string `json:"etag"`
}

func renderACL(t aclTarget, gen int64, r ACLRule, base string) aclResource {
	res := aclResource{Bucket: t.Bucket, Entity: r.Entity, Role: r.Role, Etag: etag(1)}
	bucketPath := base + "/storage/v1/b/" + url.PathEscape(t.Bucket)
	switch t.Scope {
	case "bucket":
		res.Kind, res.ID = "storage#bucketAccessControl", t.Bucket+"/"+r.Entity
		res.SelfLink = bucketPath + "/acl/" + url.PathEscape(r.Entity)
	case "default":
		res.Kind, res.ID = "storage#objectAccessControl", t.Bucket+"/"+r.Entity
		res.SelfLink = bucketPath + "/defaultObjectAcl/" + url.PathEscape(r.Entity)
	default:
		g := strconv.FormatInt(gen, 10)
		res.Kind, res.ID = "storage#objectAccessControl", t.Bucket+"/"+t.Object+"/"+g+"/"+r.Entity
		res.SelfLink = bucketPath + "/o/" + url.PathEscape(t.Object) + "/acl/" + url.PathEscape(r.Entity)
		res.Object, res.Generation = t.Object, g
	}
	return res
}

func etag(parts ...int64) string {
	s := make([]string, len(parts))
	for i, p := range parts {
		s[i] = strconv.FormatInt(p, 10)
	}
	return base64.StdEncoding.EncodeToString([]byte(strings.Join(s, "/")))
}

// ---- Helpers ----

// readJSONBody handles compressed metadata requests from clients such as the
// Hadoop connector. Object media uploads keep their own content encoding.
func readJSONBody(r *http.Request) ([]byte, error) {
	var body io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		decoded, err := gzip.NewReader(body)
		if err != nil {
			return nil, badRequest("parseError", "Invalid gzip request body.")
		}
		defer decoded.Close()
		body = decoded
	}
	data, err := io.ReadAll(io.LimitReader(body, maxJSONBody+1))
	if err != nil {
		return nil, badRequest("parseError", "Could not read the JSON request body.")
	}
	if len(data) > maxJSONBody {
		return nil, badRequest("parseError", "The JSON request body is too large.")
	}
	return data, nil
}

func decodeJSON(r *http.Request, dst any) error {
	body, err := readJSONBody(r)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return badRequest("parseError", "The request body isn't valid JSON: "+err.Error())
	}
	return nil
}

// decodeJSONFields decodes a JSON body into dst and also returns its top-level fields.
func decodeJSONFields(r *http.Request, dst any) (map[string]json.RawMessage, error) {
	body, err := readJSONBody(r)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, dst) != nil || json.Unmarshal(body, &fields) != nil {
		return nil, badRequest("parseError", "The request body isn't valid JSON.")
	}
	return fields, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, err error) {
	ae := asAPIError(err)
	if ae.Code == http.StatusNotModified {
		w.WriteHeader(ae.Code)
		return
	}
	type errItem struct {
		Domain  string `json:"domain"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	body := struct {
		Error struct {
			Code    int       `json:"code"`
			Message string    `json:"message"`
			Errors  []errItem `json:"errors"`
		} `json:"error"`
	}{}
	body.Error.Code = ae.Code
	body.Error.Message = ae.Message
	body.Error.Errors = []errItem{{"global", ae.Reason, ae.Message}}
	writeJSON(w, ae.Code, body)
}

func writeXMLError(w http.ResponseWriter, r *http.Request, err error) {
	ae := asAPIError(err)
	if ae.Code == http.StatusNotModified || r.Method == http.MethodHead {
		w.WriteHeader(ae.Code)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=UTF-8")
	w.WriteHeader(ae.Code)
	io.WriteString(w, xml.Header)
	xml.NewEncoder(w).Encode(struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}{Code: ae.xmlCode(), Message: ae.Message})
}

func intParam(q url.Values, name string) (int, error) {
	n, err := int64Param(q, name)
	return int(n), err
}

// int64Param reads an integer query parameter; missing means 0.
func int64Param(q url.Values, name string) (int64, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, badRequest("invalid", fmt.Sprintf("Invalid value for %s: %q.", name, v))
	}
	return n, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

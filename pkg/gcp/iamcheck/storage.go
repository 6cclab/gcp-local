package iamcheck

import (
	"net/http"
	"net/url"
	"strings"
)

// storageCheck is one permission a Cloud Storage request needs: on a bucket
// (and so on its project), or on a project when bucket is empty.
// storageControlService is Cloud Storage's Control API (folders, layout,
// intelligence configs), served over gRPC on the Cloud Storage port.
const storageControlService = "google.storage.control.v2.StorageControl"

type storageCheck struct {
	perm    string
	bucket  string
	object  string
	project string // when bucket is empty
}

// storagePermissions are the permissions the Cloud Storage routes ask for
// beyond those in the role tables.
var storagePermissions = []string{"storage.objects.restore"}

// storageRoute maps a Cloud Storage request to the permissions it needs.
// covered is false for paths that aren't an API call (signed URLs, uploads
// continuing a resumable session, gcp-local's own paths): they pass.
func storageRoute(r *http.Request) (checks []storageCheck, covered bool) {
	path := r.URL.EscapedPath()
	q := r.URL.Query()
	var rest string
	switch {
	case hasPrefix(path, "/storage/v1/", &rest):
		return jsonRoute(r, splitEscaped(rest), q)
	case hasPrefix(path, "/upload/storage/v1/", &rest):
		segs := splitEscaped(rest)
		if len(segs) == 3 && segs[0] == "b" && segs[2] == "o" && q.Get("upload_id") == "" && r.Method == http.MethodPost {
			return []storageCheck{{perm: "storage.objects.create", bucket: segs[1], object: q.Get("name")}}, true
		}
		return nil, false // a resumable session already started
	case hasPrefix(path, "/download/storage/v1/", &rest):
		segs := splitEscaped(rest)
		if len(segs) == 4 && segs[0] == "b" && segs[2] == "o" {
			return []storageCheck{{perm: "storage.objects.get", bucket: segs[1], object: segs[3]}}, true
		}
		return nil, false
	}
	if signed(q) || strings.HasPrefix(strings.TrimPrefix(path, "/"), "_") {
		return nil, false
	}
	// XML API: /{bucket} and /{bucket}/{object}.
	segs := splitEscaped(strings.TrimPrefix(path, "/"))
	switch {
	case len(segs) == 1 && segs[0] != "":
		switch r.Method {
		case http.MethodGet:
			return []storageCheck{{perm: "storage.objects.list", bucket: segs[0]}}, true
		case http.MethodHead:
			return []storageCheck{{perm: "storage.buckets.get", bucket: segs[0]}}, true
		}
	case len(segs) >= 2:
		perm := map[string]string{
			http.MethodGet: "storage.objects.get", http.MethodHead: "storage.objects.get",
			http.MethodPut: "storage.objects.create", http.MethodPost: "storage.objects.create",
			http.MethodDelete: "storage.objects.delete",
		}[r.Method]
		if perm != "" && strings.Join(segs[1:], "") != "" {
			return []storageCheck{{perm: perm, bucket: segs[0], object: strings.Join(segs[1:], "/")}}, true
		}
	}
	return nil, false
}

func hasPrefix(path, prefix string, rest *string) bool {
	r, ok := strings.CutPrefix(path, prefix)
	*rest = r
	return ok
}

// signed reports whether the request carries a signed URL's signature,
// which is its own authority.
func signed(q url.Values) bool {
	return q.Has("X-Goog-Signature") || q.Has("Signature") || q.Has("X-Amz-Signature")
}

// splitEscaped splits an escaped path into unescaped segments.
func splitEscaped(escaped string) []string {
	parts := strings.Split(strings.TrimSuffix(escaped, "/"), "/")
	for i, p := range parts {
		if u, err := url.PathUnescape(p); err == nil {
			parts[i] = u
		}
	}
	return parts
}

// jsonRoute covers /storage/v1/...
func jsonRoute(r *http.Request, segs []string, q url.Values) ([]storageCheck, bool) {
	if signed(q) {
		return nil, false
	}
	write := r.Method != http.MethodGet && r.Method != http.MethodHead
	one := func(perm, bucket string) ([]storageCheck, bool) {
		return []storageCheck{{perm: perm, bucket: bucket}}, true
	}
	object := func(perm string) ([]storageCheck, bool) {
		return []storageCheck{{perm: perm, bucket: segs[1], object: segs[3]}}, true
	}
	pick := func(read, other string) string {
		if write {
			return other
		}
		return read
	}
	n := len(segs)
	switch {
	case n == 1 && segs[0] == "b":
		perm := "storage.buckets.list"
		if r.Method == http.MethodPost {
			perm = "storage.buckets.create"
		}
		return []storageCheck{{perm: perm, project: q.Get("project")}}, true
	case n == 2 && segs[0] == "b":
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			return one("storage.buckets.get", segs[1])
		case http.MethodDelete:
			return one("storage.buckets.delete", segs[1])
		}
		return one("storage.buckets.update", segs[1])
	case n >= 3 && segs[0] == "b" && (segs[2] == "acl" || segs[2] == "defaultObjectAcl"):
		return one(pick("storage.buckets.getIamPolicy", "storage.buckets.setIamPolicy"), segs[1])
	case n == 3 && segs[0] == "b" && segs[2] == "iam":
		return one(pick("storage.buckets.getIamPolicy", "storage.buckets.setIamPolicy"), segs[1])
	case n == 4 && segs[0] == "b" && segs[2] == "iam" && segs[3] == "testPermissions":
		return nil, true // answers for any caller
	case n == 3 && segs[0] == "b" && segs[2] == "lockRetentionPolicy":
		return one("storage.buckets.update", segs[1])
	case n >= 3 && segs[0] == "b" && segs[2] == "notificationConfigs":
		return one(pick("storage.buckets.get", "storage.buckets.update"), segs[1])
	case n == 3 && segs[0] == "b" && segs[2] == "o":
		return one("storage.objects.list", segs[1])
	case n == 4 && segs[0] == "b" && segs[2] == "o" && segs[3] == "bulkRestore" && r.Method == http.MethodPost:
		return one("storage.objects.restore", segs[1])
	case n == 4 && segs[0] == "b" && segs[2] == "o":
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			return object("storage.objects.get")
		case http.MethodDelete:
			return object("storage.objects.delete")
		}
		return object("storage.objects.update")
	case n == 3 && segs[0] == "b" && segs[2] == "restore":
		return one("storage.buckets.restore", segs[1])
	case n >= 3 && segs[0] == "b" && segs[2] == "operations":
		if n == 5 && segs[4] == "cancel" {
			return one("storage.bucketOperations.cancel", segs[1])
		}
		return one(map[bool]string{true: "storage.bucketOperations.list", false: "storage.bucketOperations.get"}[n == 3], segs[1])
	case n >= 3 && segs[0] == "b" && segs[2] == "folders":
		switch {
		case n == 3:
			return one(pick("storage.folders.list", "storage.folders.create"), segs[1])
		case n == 7 && segs[4] == "renameTo" && segs[5] == "folders":
			return one("storage.folders.rename", segs[1])
		case r.Method == http.MethodDelete:
			return one("storage.folders.delete", segs[1])
		}
		return one("storage.folders.get", segs[1])
	case n >= 3 && segs[0] == "b" && segs[2] == "anywhereCaches":
		switch {
		case n == 3:
			return one(pick("storage.anywhereCaches.list", "storage.anywhereCaches.create"), segs[1])
		case n == 5 && (segs[4] == "pause" || segs[4] == "resume" || segs[4] == "disable"):
			return one("storage.anywhereCaches."+segs[4], segs[1])
		}
		return one(pick("storage.anywhereCaches.get", "storage.anywhereCaches.update"), segs[1])
	case n == 5 && segs[0] == "b" && segs[2] == "o" && segs[4] == "restore":
		return object("storage.objects.restore")
	case n >= 5 && segs[0] == "b" && segs[2] == "o" && segs[4] == "acl":
		return object(pick("storage.objects.getIamPolicy", "storage.objects.setIamPolicy"))
	case n == 5 && segs[0] == "b" && segs[2] == "o" && segs[4] == "compose":
		return object("storage.objects.create")
	case n == 9 && segs[0] == "b" && segs[2] == "o" && (segs[4] == "rewriteTo" || segs[4] == "copyTo"):
		return []storageCheck{
			{perm: "storage.objects.get", bucket: segs[1], object: segs[3]},
			{perm: "storage.objects.create", bucket: segs[6], object: segs[8]},
		}, true
	}
	return nil, false
}

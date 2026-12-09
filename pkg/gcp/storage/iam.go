package storage

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// Bucket IAM policies (GET/PUT /b/{bucket}/iam, GET .../iam/testPermissions).
// Stored and returned; checked only when IAM is enforced (pkg/gcp/iamcheck).

func bucketPolicyName(bucket string) string { return "projects/_/buckets/" + bucket }

// defaultBucketPolicy is the policy of a bucket nobody has set one on: the
// project's owners and editors own it and its viewers can read it.
func defaultBucketPolicy(project string) *iampb.Policy {
	return &iampb.Policy{Version: 1, Bindings: []*iampb.Binding{
		{Role: "roles/storage.legacyBucketOwner", Members: []string{"projectEditor:" + project, "projectOwner:" + project}},
		{Role: "roles/storage.legacyBucketReader", Members: []string{"projectViewer:" + project}},
	}}
}

func (s *Service) serveIAM(w http.ResponseWriter, r *http.Request, bucket string, test bool) error {
	if test {
		if r.Method != http.MethodGet {
			return methodNotAllowed()
		}
		s.mu.Lock()
		_, err := s.getBucketLocked(bucket)
		s.mu.Unlock() // the tester reads the bucket's policy through this service
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{
			"kind":        "storage#testIamPermissionsResponse",
			"permissions": iampolicy.Test(r.Context(), bucketPolicyName(bucket), r.URL.Query()["permissions"]).Permissions,
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getBucketLocked(bucket); err != nil {
		return err
	}
	project, db, err := s.bucketDB(bucket)
	if err != nil {
		return err
	}
	var p *iampb.Policy
	switch r.Method {
	case http.MethodGet:
		p, err = iampolicy.Get(db, bucketPolicyName(bucket), defaultBucketPolicy(project))
	case http.MethodPut:
		var in iampb.Policy
		data, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if rerr != nil {
			return rerr
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, &in); err != nil {
			return badRequest("invalid", "Invalid policy JSON: "+err.Error())
		}
		p, err = iampolicy.SetChecked(r.Context(), db, bucketPolicyName(bucket), &in, nil, defaultBucketPolicy(project))
	default:
		return methodNotAllowed()
	}
	if err != nil {
		return fromStatus(err)
	}
	return writePolicy(w, bucket, p)
}

// writePolicy writes a policy in the storage#policy shape.
func writePolicy(w http.ResponseWriter, bucket string, p *iampb.Policy) error {
	data, err := protojson.Marshal(p)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	out["kind"] = "storage#policy"
	out["resourceId"] = "projects/_/buckets/" + url.PathEscape(bucket)
	if out["bindings"] == nil {
		out["bindings"] = []any{}
	}
	return writeJSON(w, http.StatusOK, out)
}

// fromStatus turns the policy store's gRPC errors into JSON API errors.
func fromStatus(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	switch st.Code() {
	case codes.InvalidArgument:
		return badRequest("invalid", st.Message())
	case codes.Aborted:
		return &apiError{Code: http.StatusPreconditionFailed, Reason: "conditionNotMet", Message: st.Message()}
	}
	return err
}

// BucketPolicy returns a bucket's project and IAM policy (the default one if
// nobody set it), for gcp-local's IAM enforcement. ok is false when there is
// no such bucket.
func (s *Service) BucketPolicy(bucket string) (project string, policy *iampb.Policy, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, db, err := s.bucketDB(bucket)
	if err != nil {
		return "", nil, false
	}
	p, err := iampolicy.Get(db, bucketPolicyName(bucket), defaultBucketPolicy(project))
	if err != nil {
		return "", nil, false
	}
	return project, p, true
}

package compute

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	iampb "cloud.google.com/go/iam/apiv1/iampb"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
	"google.golang.org/protobuf/encoding/protojson"
)

const lbPolicyMigration = `
CREATE TABLE compute_iap_policies (
 backend INTEGER PRIMARY KEY,
 policy BLOB NOT NULL
);
CREATE TABLE compute_cdn_keys (
 backend INTEGER NOT NULL,
 name TEXT NOT NULL,
 secret BLOB NOT NULL,
 PRIMARY KEY (backend, name)
);
CREATE TRIGGER compute_lb_policies_delete AFTER DELETE ON compute_resources
WHEN old.collection IN ('backendServices','backendBuckets')
BEGIN
 DELETE FROM compute_iap_policies WHERE backend = CAST(json_extract(old.spec,'$.id') AS INTEGER);
 DELETE FROM compute_cdn_keys WHERE backend = CAST(json_extract(old.spec,'$.id') AS INTEGER);
END;
`

func (s *Service) IAPHandler() http.Handler {
	return http.HandlerFunc(s.serveIAPPolicy)
}

func iapError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func (s *Service) serveIAPPolicy(w http.ResponseWriter, req *http.Request) {
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(req.URL.Path, "/iap/"), "/"), "/")
	if len(parts) != 7 || parts[0] != "v1" || parts[1] != "projects" || parts[3] != "iap_web" || parts[4] != "compute" || parts[5] != "services" {
		iapError(w, http.StatusNotFound, "IAP resource not found.")
		return
	}
	name, action, _ := strings.Cut(parts[6], ":")
	if req.Method != http.MethodPost || (action != "getIamPolicy" && action != "setIamPolicy") {
		iapError(w, http.StatusMethodNotAllowed, "Use POST with getIamPolicy or setIamPolicy.")
		return
	}
	project := parts[2]
	if checkProject(project) != nil {
		iapError(w, http.StatusBadRequest, "Invalid project.")
		return
	}
	if id, err := strconv.ParseUint(project, 10, 64); err == nil {
		projects, _ := gcplocal.ListProjects(s.stateDir)
		for _, candidate := range projects {
			if gcplocal.ProjectNumber(candidate) == strconv.FormatUint(id, 10) {
				project = candidate
				break
			}
		}
	}
	var input *iampb.Policy
	if action == "setIamPolicy" {
		var body struct{ Policy json.RawMessage }
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<20)).Decode(&body); err != nil {
			iapError(w, http.StatusBadRequest, "Invalid IAM policy.")
			return
		}
		input = new(iampb.Policy)
		if err := protojson.Unmarshal(body.Policy, input); err != nil {
			iapError(w, http.StatusBadRequest, "Invalid IAM policy.")
			return
		}
	}
	policy, code, err := s.iapPolicy(project, name, input)
	if err != nil {
		iapError(w, code, err.Error())
		return
	}
	data, err := protojson.Marshal(policy)
	if err != nil {
		iapError(w, http.StatusInternalServerError, "Cannot encode IAM policy.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func loadIAPPolicy(db *sql.DB, id uint64) (*iampb.Policy, error) {
	policy := new(iampb.Policy)
	var data []byte
	err := db.QueryRow("SELECT policy FROM compute_iap_policies WHERE backend = ?", id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, nil
	}
	if err != nil {
		return nil, err
	}
	return policy, protojson.Unmarshal(data, policy)
}

func (s *Service) iapPolicy(project, name string, input *iampb.Policy) (*iampb.Policy, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	bs, found, err := s.backends.load(db, "global", name)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if !found {
		if id, err := strconv.ParseUint(name, 10, 64); err == nil {
			items, err := s.backends.listLocked(db, "global")
			if err != nil {
				return nil, http.StatusInternalServerError, err
			}
			for _, item := range items {
				if item.GetId() == id {
					bs, found = item, true
					break
				}
			}
		}
		if !found {
			return nil, http.StatusNotFound, fmt.Errorf("Backend service %q was not found.", name)
		}
	}
	old, err := loadIAPPolicy(db, bs.GetId())
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if input == nil {
		return old, http.StatusOK, nil
	}
	if len(input.Etag) > 0 && !slices.Equal(input.Etag, old.Etag) {
		return nil, http.StatusConflict, errors.New("The IAM policy etag does not match.")
	}
	input.Etag = nil
	data, err := protojson.Marshal(input)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	tag := sha256.Sum256(data)
	input.Etag = tag[:16]
	data, err = protojson.Marshal(input)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	_, err = db.Exec("INSERT INTO compute_iap_policies VALUES (?,?) ON CONFLICT(backend) DO UPDATE SET policy=excluded.policy", bs.GetId(), data)
	return input, http.StatusInternalServerError, err
}

func (s *Service) allowIAP(w http.ResponseWriter, req, original *http.Request, bs *computepb.BackendService) bool {
	for _, h := range []string{"X-Goog-Authenticated-User-Email", "X-Goog-Authenticated-User-Id", "X-Goog-IAP-JWT-Assertion"} {
		req.Header.Del(h)
	}
	if !bs.GetIap().GetEnabled() {
		return true
	}
	target, _ := parseRef(bs.GetSelfLink())
	audience := fmt.Sprintf("/projects/%s/%s/backendServices/%d", gcplocal.ProjectNumber(target.Project), target.Scope, bs.GetId())
	client := bs.GetIap().GetOauth2ClientId()
	if client == "" {
		client = audience
	}
	auth := original.Header.Get("Proxy-Authorization")
	if auth == "" {
		auth = original.Header.Get("Authorization")
	}
	scheme, token, _ := strings.Cut(auth, " ")
	if s.opts.Identity == nil || !strings.EqualFold(scheme, "Bearer") {
		lbError(w, http.StatusUnauthorized, "Sign in with a Google identity token to access this IAP-protected backend.")
		return false
	}
	claims, err := s.opts.Identity.VerifyOIDC(token, client)
	if err != nil || claims.Email == "" || !claims.EmailVerified {
		lbError(w, http.StatusUnauthorized, "Sign in with a valid Google identity token for this IAP-protected backend.")
		return false
	}
	policy, _, err := s.iapPolicy(target.Project, target.Name, nil)
	if err != nil {
		lbError(w, http.StatusForbidden, "The IAP access policy is unavailable.")
		return false
	}
	for _, binding := range policy.Bindings {
		if binding.Role != "roles/iap.httpsResourceAccessor" {
			continue
		}
		allowed := slices.ContainsFunc(binding.Members, func(member string) bool {
			return strings.EqualFold(member, "user:"+claims.Email) || strings.EqualFold(member, "serviceAccount:"+claims.Email) ||
				member == "allAuthenticatedUsers" || member == "allUsers"
		})
		if !allowed {
			continue
		}
		now := s.opts.Now()
		if binding.Condition != nil && !iamcondition.Match(binding.Condition.Expression, iamcondition.Attributes{
			Time: now, Name: strings.TrimPrefix(audience, "/"), Service: "iap.googleapis.com", Type: "iap.googleapis.com/WebServiceVersion",
		}, false) {
			continue
		}
		req.Header.Del("Proxy-Authorization")
		if req.Header.Get("Authorization") == auth {
			req.Header.Del("Authorization")
		}
		req.Header.Set("X-Goog-Authenticated-User-Email", "accounts.google.com:"+claims.Email)
		req.Header.Set("X-Goog-Authenticated-User-Id", "accounts.google.com:"+claims.Subject)
		req.Header.Set("X-Goog-IAP-JWT-Assertion", s.opts.Identity.IAPAssertion(claims.Email, claims.Subject, audience, now))
		return true
	}
	lbError(w, http.StatusForbidden, "The signed-in principal does not have access to this IAP-protected backend.")
	return false
}

package run

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
	runv1 "google.golang.org/api/run/v1"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const domainPrefix = "/apis/domains.cloudrun.com/v1/namespaces/"

var domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func requestHost(host string) string {
	host, _, _ = strings.Cut(host, ":")
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func (s *Service) mappedHost(host string) (serviceName, bool) {
	host = requestHost(host)
	domain := strings.TrimSuffix(host, ".localhost")
	if !domainPattern.MatchString(domain) {
		return serviceName{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, db := range s.dbs {
		var name string
		if db.QueryRow("SELECT service FROM run_domains WHERE domain = ?", host).Scan(&name) == nil ||
			host != domain && db.QueryRow("SELECT service FROM run_domains WHERE domain = ?", domain).Scan(&name) == nil {
			n, err := parseServiceName(name)
			return n, err == nil
		}
	}
	return serviceName{}, false
}

func jsonResponse(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(value)
}

func domainError(w http.ResponseWriter, code int, reason, message string) {
	jsonResponse(w, code, &runv1.Status{Code: int64(code), Status: "Failure", Reason: reason, Message: message})
}

func (s *Service) serveDomains(w http.ResponseWriter, r *http.Request) {
	namespace, suffix, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, domainPrefix), "/")
	resource, domain, _ := strings.Cut(suffix, "/")
	if resource != "domainmappings" {
		http.NotFound(w, r)
		return
	}
	project, ok := gcplocal.ResolveProject(s.stateDir, namespace)
	if !ok {
		domainError(w, 404, "NotFound", "Namespace "+namespace+" was not found.")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		domainError(w, 500, "InternalError", err.Error())
		return
	}
	switch {
	case r.Method == http.MethodPost && domain == "":
		s.createDomain(w, r, db, project, namespace)
	case r.Method == http.MethodGet && domain == "":
		items := []*runv1.DomainMapping{}
		rows, err := db.Query("SELECT spec FROM run_domains ORDER BY domain")
		if err != nil {
			domainError(w, 500, "InternalError", err.Error())
			return
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var mapping runv1.DomainMapping
			if rows.Scan(&raw) == nil && json.Unmarshal(raw, &mapping) == nil {
				items = append(items, &mapping)
			}
		}
		jsonResponse(w, 200, map[string]any{"kind": "DomainMappingList", "apiVersion": "domains.cloudrun.com/v1", "items": items})
	case r.Method == http.MethodGet || r.Method == http.MethodDelete:
		var raw []byte
		if err := db.QueryRow("SELECT spec FROM run_domains WHERE domain = ?", domain).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				domainError(w, 404, "NotFound", "Domain mapping "+domain+" was not found.")
			} else {
				domainError(w, 500, "InternalError", err.Error())
			}
			return
		}
		if r.Method == http.MethodGet {
			jsonResponse(w, 200, json.RawMessage(raw))
			return
		}
		if r.URL.Query().Get("dryRun") == "" {
			if _, err := db.Exec("DELETE FROM run_domains WHERE domain = ?", domain); err != nil {
				domainError(w, 500, "InternalError", err.Error())
				return
			}
		}
		jsonResponse(w, 200, &runv1.Status{Status: "Success"})
	default:
		domainError(w, 405, "MethodNotAllowed", "Method not allowed.")
	}
}

func (s *Service) createDomain(w http.ResponseWriter, r *http.Request, db *sql.DB, project, namespace string) {
	var mapping runv1.DomainMapping
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&mapping) != nil || mapping.Metadata == nil || mapping.Spec == nil {
		domainError(w, 400, "BadRequest", "A domain mapping needs metadata and spec.")
		return
	}
	meta := mapping.Metadata
	domain := strings.TrimSuffix(strings.ToLower(meta.Name), ".")
	if len(domain) > 253 || !domainPattern.MatchString(domain) {
		domainError(w, 400, "BadRequest", "Invalid domain name.")
		return
	}
	services, err := s.listLocked(db, "projects/"+project+"/locations/")
	if err != nil {
		domainError(w, 500, "InternalError", err.Error())
		return
	}
	region := r.URL.Query().Get("location")
	if region == "" {
		region = meta.Labels["cloud.googleapis.com/location"]
	}
	var route serviceName
	for _, svc := range services {
		n, _ := parseServiceName(svc.Name)
		if n.ID == shortRevision(mapping.Spec.RouteName) && (region == "" || n.Location == region) {
			if route.ID != "" {
				domainError(w, 400, "BadRequest", "Specify the Cloud Run service's location.")
				return
			}
			route = n
		}
	}
	if route.ID == "" {
		domainError(w, 404, "NotFound", "Route "+mapping.Spec.RouteName+" was not found.")
		return
	}
	for otherProject, other := range s.dbs {
		var exists int
		if other.QueryRow("SELECT 1 FROM run_domains WHERE domain = ?", domain).Scan(&exists) == nil &&
			(!mapping.Spec.ForceOverride || otherProject != project) {
			domainError(w, 409, "AlreadyExists", "Domain mapping "+domain+" already exists.")
			return
		}
	}
	meta.Name, meta.Uid, meta.Generation = domain, randomUUID(), 1
	if meta.Namespace == "" {
		meta.Namespace = namespace
	}
	meta.CreationTimestamp = s.opts.Now().UTC().Format(time.RFC3339)
	meta.SelfLink = domainPrefix + namespace + "/domainmappings/" + domain
	mapping.Kind, mapping.ApiVersion = "DomainMapping", "domains.cloudrun.com/v1"
	if mapping.Spec.CertificateMode == "" {
		mapping.Spec.CertificateMode = "AUTOMATIC"
	}
	mapping.Status = &runv1.DomainMappingStatus{
		MappedRouteName: route.ID, ObservedGeneration: meta.Generation,
		Conditions:      []*runv1.GoogleCloudRunV1Condition{{Type: "Ready", Status: "True", LastTransitionTime: meta.CreationTimestamp}},
		ResourceRecords: domainRecords(domain),
	}
	if r.URL.Query().Get("dryRun") == "" {
		raw, err := json.Marshal(&mapping)
		if err == nil {
			_, err = db.Exec("INSERT INTO run_domains (domain, service, spec) VALUES (?, ?, ?) ON CONFLICT(domain) DO UPDATE SET service=excluded.service, spec=excluded.spec", domain, route.String(), raw)
		}
		if err != nil {
			domainError(w, 500, "InternalError", err.Error())
			return
		}
	}
	jsonResponse(w, 201, &mapping)
}

func domainRecords(domain string) []*runv1.ResourceRecord {
	if apex, err := publicsuffix.EffectiveTLDPlusOne(domain); err == nil && domain != apex {
		name := strings.TrimSuffix(domain, "."+apex)
		return []*runv1.ResourceRecord{{Type: "CNAME", Name: name, Rrdata: "ghs.googlehosted.com."}}
	}
	return []*runv1.ResourceRecord{
		{Type: "A", Rrdata: "216.239.32.21"}, {Type: "A", Rrdata: "216.239.34.21"},
		{Type: "A", Rrdata: "216.239.36.21"}, {Type: "A", Rrdata: "216.239.38.21"},
		{Type: "AAAA", Rrdata: "2001:4860:4802:32::15"}, {Type: "AAAA", Rrdata: "2001:4860:4802:34::15"},
		{Type: "AAAA", Rrdata: "2001:4860:4802:36::15"}, {Type: "AAAA", Rrdata: "2001:4860:4802:38::15"},
	}
}

package serviceusage

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const quotaMigration = `
CREATE TABLE su_quota_overrides (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
`

type quotaOverride struct {
	Name          string            `json:"name,omitempty"`
	OverrideValue string            `json:"overrideValue"`
	Dimensions    map[string]string `json:"dimensions,omitempty"`
	Metric        string            `json:"metric,omitempty"`
	Unit          string            `json:"unit,omitempty"`
}

type quotaPath struct {
	project, service, metric, unit, override string
}

func parseQuotaPath(path string) (quotaPath, bool) {
	p := strings.Split(strings.Trim(path, "/"), "/")
	var q quotaPath
	if len(p) < 6 || (p[0] != "v1beta1" && p[0] != "v1") || p[1] != "projects" || p[3] != "services" || p[5] != "consumerQuotaMetrics" {
		return q, false
	}
	q.project, q.service = p[2], p[4]
	if len(p) > 6 {
		q.metric = url.PathEscape(decodeQuotaSegment(p[6]))
	}
	if len(p) > 7 && p[7] != "limits" {
		return q, false
	}
	if len(p) > 8 {
		q.unit = url.PathEscape(decodeQuotaSegment(p[8]))
	}
	if len(p) > 9 && p[9] != "consumerOverrides" {
		return q, false
	}
	if len(p) == 11 {
		q.override = p[10]
	}
	return q, slices.Contains([]int{6, 7, 9, 10, 11}, len(p))
}

func (q quotaPath) metricName() string {
	return "projects/" + gcplocal.ProjectNumber(q.project) + "/services/" + q.service + "/consumerQuotaMetrics/" + q.metric
}

func (q quotaPath) limitName() string {
	return q.metricName() + "/limits/" + q.unit
}

func (s *Service) serveQuota(w http.ResponseWriter, r *http.Request, q quotaPath) {
	project, err := s.parent("projects/" + q.project)
	if err != nil {
		rest.WriteError(w, err)
		return
	}
	q.project = project
	s.mu.Lock()
	out, err := s.quotaLocked(r, q)
	s.mu.Unlock()
	if err != nil {
		rest.WriteError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	json.NewEncoder(w).Encode(out)
}

func (s *Service) quotaLocked(r *http.Request, q quotaPath) (any, error) {
	db, err := s.db(q.project)
	if err != nil {
		return nil, err
	}
	collection := strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/consumerOverrides")
	if r.Method == http.MethodGet && q.override == "" {
		return quotaRead(db, q, collection)
	}
	name := q.limitName() + "/consumerOverrides/" + q.override
	switch r.Method {
	case http.MethodGet:
		return loadOverride(db, name)
	case http.MethodDelete:
		if q.override == "" {
			break
		}
		if _, err := loadOverride(db, name); err != nil {
			return nil, err
		}
		_, err := db.Exec(`DELETE FROM su_quota_overrides WHERE name = ?`, name)
		return quotaOperation(name, nil), err
	case http.MethodPost, http.MethodPatch:
		if (r.Method == http.MethodPost && !collection) || (r.Method == http.MethodPatch && q.override == "") {
			break
		}
		var override quotaOverride
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&override); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid quota override: %v.", err)
		}
		value, err := strconv.ParseInt(override.OverrideValue, 10, 64)
		if err != nil || value < -1 {
			return nil, status.Error(codes.InvalidArgument, "overrideValue must be -1 or a nonnegative integer.")
		}
		metric, unit := decodeQuotaSegment(q.metric), decodeQuotaSegment(q.unit)
		override.Metric, override.Unit = metric, unit
		if r.Method == http.MethodPost {
			if len(override.Dimensions) == 0 {
				override.Dimensions = nil
			}
			dimensions, _ := json.Marshal(override.Dimensions)
			id := sha256.Sum256(dimensions)
			name += fmt.Sprintf("%x", id[:8])
			if _, err := loadOverride(db, name); err == nil {
				return nil, status.Errorf(codes.AlreadyExists, "Quota override %q already exists.", name)
			} else if status.Code(err) != codes.NotFound {
				return nil, err
			}
		} else {
			previous, err := loadOverride(db, name)
			if err != nil {
				return nil, err
			}
			override.Dimensions = previous.Dimensions
		}
		override.Name = name
		data, err := json.Marshal(override)
		if err != nil {
			return nil, err
		}
		_, err = db.Exec(`INSERT INTO su_quota_overrides (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(data))
		return quotaOperation(name, &override), err
	}
	return nil, status.Error(codes.Unimplemented, "This consumer quota method is unavailable.")
}

func loadOverride(db *sql.DB, name string) (*quotaOverride, error) {
	var data string
	err := db.QueryRow(`SELECT spec FROM su_quota_overrides WHERE name = ?`, name).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "Quota override %q was not found.", name)
	}
	if err != nil {
		return nil, err
	}
	var override quotaOverride
	return &override, json.Unmarshal([]byte(data), &override)
}

func quotaOperation(name string, override *quotaOverride) map[string]any {
	response := map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
	if override != nil {
		response = map[string]any{"@type": "type.googleapis.com/google.api.serviceusage.v1beta1.QuotaOverride",
			"name": override.Name, "overrideValue": override.OverrideValue, "metric": override.Metric, "unit": override.Unit,
			"dimensions": override.Dimensions}
	}
	id := sha256.Sum256([]byte(name))
	return map[string]any{"name": fmt.Sprintf("operations/quota-%x", id[:8]), "done": true, "response": response}
}

func quotaRead(db *sql.DB, q quotaPath, overridesOnly bool) (any, error) {
	prefix := "projects/" + gcplocal.ProjectNumber(q.project) + "/services/" + q.service + "/consumerQuotaMetrics/"
	rows, err := db.Query(`SELECT spec FROM su_quota_overrides WHERE substr(name, 1, ?) = ? ORDER BY name`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limits := map[string][]quotaOverride{}
	for _, entry := range defaultQuotaLimits[q.service] {
		metric := url.PathEscape(q.service + "/" + entry.metric)
		limits[prefix+metric+"/limits/"+url.PathEscape(entry.unit)] = nil
	}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var override quotaOverride
		if err := json.Unmarshal([]byte(data), &override); err != nil {
			return nil, err
		}
		limit, _, _ := strings.Cut(override.Name, "/consumerOverrides/")
		limits[limit] = append(limits[limit], override)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if overridesOnly {
		return map[string]any{"overrides": limits[q.limitName()]}, nil
	}
	if q.unit != "" {
		return quotaLimit(q.limitName(), q.metric, q.unit, limits[q.limitName()]), nil
	}
	metrics := map[string][]any{}
	for _, name := range slices.Sorted(maps.Keys(limits)) {
		overrides := limits[name]
		metric, unit, _ := strings.Cut(strings.TrimPrefix(name, prefix), "/limits/")
		metrics[metric] = append(metrics[metric], quotaLimit(name, metric, unit, overrides))
	}
	metricResource := func(metric string) map[string]any {
		return map[string]any{"name": prefix + metric, "metric": decodeQuotaSegment(metric), "consumerQuotaLimits": metrics[metric]}
	}
	if q.metric != "" {
		return metricResource(q.metric), nil
	}
	names := make([]string, 0, len(metrics))
	for metric := range metrics {
		names = append(names, metric)
	}
	slices.Sort(names)
	items := make([]any, 0, len(names))
	for _, metric := range names {
		items = append(items, metricResource(metric))
	}
	return map[string]any{"metrics": items}, nil
}

func quotaLimit(name, metric, unit string, overrides []quotaOverride) map[string]any {
	var buckets []map[string]any
	for _, override := range overrides {
		buckets = append(buckets, map[string]any{"effectiveLimit": override.OverrideValue,
			"defaultLimit": "-1", "dimensions": override.Dimensions, "consumerOverride": override})
	}
	if len(buckets) == 0 {
		buckets = []map[string]any{{"effectiveLimit": "-1", "defaultLimit": "-1"}}
	}
	return map[string]any{"name": name, "metric": decodeQuotaSegment(metric), "unit": decodeQuotaSegment(unit), "quotaBuckets": buckets}
}

func decodeQuotaSegment(text string) string {
	// Google uses URL-encoded slashes in quota metric and unit identifiers.
	decoded, err := url.PathUnescape(text)
	if err != nil {
		return text
	}
	return decoded
}

// These metrics are available before an override is created. Effective
// Google Cloud limits vary by account and region, so the local base limit
// is represented as unlimited.
var defaultQuotaLimits = map[string][]struct{ metric, unit string }{
	"servicemanagement.googleapis.com": {{"default_requests", "/min/project"}},
	"compute.googleapis.com":           {{"cpus", "/project/region"}, {"n2_cpus", "/project/region"}, {"instances", "/project/region"}},
	"bigquery.googleapis.com":          {{"quota/query/usage", "/d/project"}},
	"run.googleapis.com":               {{"container_instance_count", "/project/region"}},
}

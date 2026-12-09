package storage

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// MetricsHandler adds per-bucket request counts for the JSON and XML APIs.
func (s *Service) MetricsHandler(record gcplocal.MetricRecorder) http.Handler {
	if record == nil {
		return s.Handler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucket, method := metricRequest(r)
		if bucket == "" {
			s.serveHTTP(w, r)
			return
		}
		current, _ := s.GetBucket(bucket, conditions{})
		writer := &gcplocal.StatusWriter{ResponseWriter: w}
		s.serveHTTP(writer, r)
		if current == nil {
			current, _ = s.GetBucket(bucket, conditions{})
		}
		if current == nil {
			return
		}
		record(gcplocal.ServiceMetric{
			Project: current.Project, Type: "storage.googleapis.com/api/request_count", ResourceType: "gcs_bucket",
			ResourceLabels: map[string]string{"bucket_name": bucket, "location": current.Location},
			Labels:         map[string]string{"method": method, "response_code": strconv.Itoa(max(writer.Code, http.StatusOK))},
			Value:          1,
		})
	})
}

func metricRequest(r *http.Request) (bucket, method string) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	for _, prefix := range []string{"storage/v1/", "upload/storage/v1/", "download/storage/v1/"} {
		if tail, ok := strings.CutPrefix(path, prefix); ok {
			parts := strings.Split(tail, "/")
			if len(parts) < 2 || parts[0] != "b" {
				return "", ""
			}
			kind := "Buckets"
			if len(parts) > 2 && parts[2] == "o" {
				kind = "Objects"
			}
			action := storageMetricAction(r.Method)
			if kind == "Objects" && len(parts) == 3 && strings.EqualFold(action, "Get") {
				action = "List"
			}
			return parts[1], "storage." + strings.ToLower(kind) + "." + strings.ToLower(action)
		}
	}
	bucket, object, _ := strings.Cut(path, "/")
	kind := "buckets"
	if object != "" {
		kind = "objects"
	}
	return bucket, "storage." + kind + "." + strings.ToLower(storageMetricAction(r.Method))
}

func storageMetricAction(method string) string {
	switch method {
	case http.MethodHead:
		return "Get"
	case http.MethodPost:
		return "Insert"
	case http.MethodPut:
		return "Update"
	default:
		return method
	}
}

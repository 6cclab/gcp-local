package logging

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

type analyticsQuery struct {
	Query string `json:"query"`
}

func (s *Service) analyticsHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/v2/")
		if !ok || r.Method != http.MethodPost || !strings.HasSuffix(path, ":queryData") {
			next.ServeHTTP(w, r)
			return
		}
		var req analyticsQuery
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1_000_000)).Decode(&req)
		var result []byte
		if err == nil {
			result, err = s.queryData(r.Context(), strings.TrimSuffix(path, ":queryData"), req.Query)
		} else {
			err = status.Error(codes.InvalidArgument, "Expected a JSON body with a query string.")
		}
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			st := status.Convert(err)
			httpCode := http.StatusBadRequest
			if st.Code() == codes.Unimplemented {
				httpCode = http.StatusNotImplemented
			}
			if st.Code() == codes.ResourceExhausted {
				httpCode = http.StatusTooManyRequests
			}
			if st.Code() == codes.NotFound {
				httpCode = http.StatusNotFound
			}
			w.WriteHeader(httpCode)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": httpCode, "message": st.Message(), "status": st.Code().String(),
			}})
			return
		}
		w.Write(result)
	})
}

func (s *Service) queryData(ctx context.Context, parent, query string) ([]byte, error) {
	parent = strings.Split(parent, "/locations/")[0]
	key, err := parseScope(parent)
	if err != nil {
		return nil, err
	}
	engine, ok := s.opts.BigQuery.(interface {
		QueryLogRows(context.Context, string, string) ([]byte, error)
	})
	if !ok {
		return nil, status.Error(codes.Unimplemented, "Log Analytics SQL requires the BigQuery service.")
	}
	query = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))
	parts := strings.Fields(query)
	if len(parts) == 0 || !(strings.EqualFold(parts[0], "SELECT") || strings.EqualFold(parts[0], "WITH")) {
		return nil, status.Error(codes.InvalidArgument, "Log Analytics expects a GoogleSQL SELECT query.")
	}
	resolved := map[string]string{}
	rewritten, err := bigquery.RewriteSQLIdentifiers(query, true, func(name string) (string, error) {
		if sql := resolved[name]; sql != "" {
			return sql, nil
		}
		resource := name
		if !strings.Contains(name, "/locations/") {
			// Observability Analytics uses PROJECT.LOCATION.BUCKET.VIEW.
			fields := strings.Split(name, ".")
			if len(fields) != 4 {
				return "", nil
			}
			resource = bucketName(fields[0], fields[1], fields[2]) + "/views/" + fields[3]
		}
		sql, err := s.analyticsSource(resource)
		if err == nil {
			resolved[name] = sql
		}
		return sql, err
	})
	if err != nil {
		if status.Code(err) == codes.Unknown {
			err = status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, err
	}
	if len(rewritten) > 1_000_000 {
		return nil, status.Error(codes.ResourceExhausted, "Expanded query exceeds the local 1 MB SQL limit.")
	}
	if len(resolved) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Name an analytics-enabled log bucket or view in backticks.")
	}
	if strings.Contains(key, "/") {
		key = gcplocal.HierarchyProject
	}
	result, err := engine.QueryLogRows(ctx, key, "SELECT * FROM ("+rewritten+"\n)")
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return result, nil
}

func (s *Service) analyticsSource(name string) (string, error) {
	bucket, _, view := strings.Cut(name, "/views/")
	key, _, _, err := parseBucketName(bucket)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.activeBucketLocked(key, bucket)
	if err != nil {
		return "", err
	}
	if !b.AnalyticsEnabled {
		return "", status.Error(codes.FailedPrecondition, "Log Analytics is disabled for "+bucket+".")
	}
	var f filter
	if view {
		sc, err := s.scopeLocked(name)
		if err != nil {
			return "", err
		}
		f = sc.view
	}
	s.purgeLocked(key, s.opts.Now())
	db, err := s.db(key)
	if err != nil {
		return "", err
	}
	entries, err := readBucketEntries(db, bucket, f)
	if err != nil {
		return "", err
	}
	sql, err := bigquery.LogRowsSQL(analyticsRows(entries))
	if err != nil {
		return "", status.Error(codes.ResourceExhausted, err.Error())
	}
	return sql, nil
}
